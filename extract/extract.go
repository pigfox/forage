// Package extract pulls named fields out of HTML with CSS selectors.
//
// Each field lists selectors in order of preference; the first one that
// yields a non-empty value wins, so a site's old and new markup can both be
// listed while it migrates. A field marked Required that no selector finds
// is an error naming the field — markup changes fail loudly instead of
// quietly producing records full of empty strings.
package extract

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"github.com/andybalholm/cascadia"
)

// Selector finds a value: the text of the first element matching CSS, or
// the named attribute of it when Attr is set.
type Selector struct {
	CSS  string
	Attr string
}

// Text selects the text of the first element matching css.
func Text(css string) Selector { return Selector{CSS: css} }

// Attr selects an attribute of the first element matching css.
func Attr(css, attr string) Selector { return Selector{CSS: css, Attr: attr} }

// String renders a selector for error messages: "css" or "css@attr".
func (s Selector) String() string {
	if s.Attr == "" {
		return s.CSS
	}
	return s.CSS + "@" + s.Attr
}

// Field is one named value and the selectors that may hold it, best first.
type Field struct {
	Name      string
	Selectors []Selector
	Required  bool
}

// Set is the fields extracted together, such as the parts of one product.
type Set struct {
	Fields []Field
}

// Record is one extraction: field name to value. Optional fields that
// matched nothing are absent.
type Record map[string]string

// ErrMissingField matches any *MissingFieldError with errors.Is.
var ErrMissingField = errors.New("extract: required field missing")

// MissingFieldError names the required fields no selector found.
type MissingFieldError struct {
	Fields []string
	// Item is the index of the item, for ExtractAll, or -1.
	Item int
}

func (e *MissingFieldError) Error() string {
	where := ""
	if e.Item >= 0 {
		where = fmt.Sprintf(" in item %d", e.Item)
	}
	return fmt.Sprintf("extract: required field %s matched none of its selectors%s",
		strings.Join(quoteAll(e.Fields), ", "), where)
}

// Is makes errors.Is(err, ErrMissingField) true.
func (e *MissingFieldError) Is(target error) bool { return target == ErrMissingField }

// ErrNoItems matches any *NoItemsError with errors.Is.
var ErrNoItems = errors.New("extract: no items matched")

// NoItemsError is returned by ExtractAll when the item selector matches
// nothing, which usually means the list's markup changed.
type NoItemsError struct {
	Selector string
}

func (e *NoItemsError) Error() string {
	return fmt.Sprintf("extract: item selector %q matched nothing", e.Selector)
}

// Is makes errors.Is(err, ErrNoItems) true.
func (e *NoItemsError) Is(target error) bool { return target == ErrNoItems }

func quoteAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = fmt.Sprintf("%q", s)
	}
	return out
}

// Validate checks that every field has a unique, non-empty name and at
// least one selector, and that every selector compiles.
func (s Set) Validate() error {
	seen := map[string]bool{}
	for i, f := range s.Fields {
		if f.Name == "" {
			return fmt.Errorf("extract: field %d has no name", i)
		}
		if seen[f.Name] {
			return fmt.Errorf("extract: field %q is declared twice", f.Name)
		}
		seen[f.Name] = true
		if len(f.Selectors) == 0 {
			return fmt.Errorf("extract: field %q has no selectors", f.Name)
		}
		for _, sel := range f.Selectors {
			if _, err := cascadia.Compile(sel.CSS); err != nil {
				return fmt.Errorf("extract: field %q selector %q: %w", f.Name, sel.CSS, err)
			}
		}
	}
	return nil
}

// Parse reads an HTML document.
func Parse(r io.Reader) (*goquery.Document, error) {
	doc, err := goquery.NewDocumentFromReader(r)
	if err != nil {
		return nil, fmt.Errorf("extract: %w", err)
	}
	return doc, nil
}

// ExtractHTML validates the set, parses the HTML in r and extracts one
// record from the whole document.
func (s Set) ExtractHTML(r io.Reader) (Record, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	doc, err := Parse(r)
	if err != nil {
		return nil, err
	}
	return s.extract(doc.Selection, -1)
}

// ExtractAllHTML parses the HTML in r and runs ExtractAll over the whole
// document.
func (s Set) ExtractAllHTML(r io.Reader, itemCSS string) ([]Record, error) {
	doc, err := Parse(r)
	if err != nil {
		return nil, err
	}
	return s.ExtractAll(doc.Selection, itemCSS)
}

// Extract pulls one record from root. On a missing required field it
// returns the fields it did find along with a *MissingFieldError.
func (s Set) Extract(root *goquery.Selection) (Record, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return s.extract(root, -1)
}

// ExtractAll pulls one record from each element matching itemCSS, such as
// each product card on a listing page. It fails if nothing matches itemCSS,
// or on the first item missing a required field.
func (s Set) ExtractAll(root *goquery.Selection, itemCSS string) ([]Record, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	if _, err := cascadia.Compile(itemCSS); err != nil {
		return nil, fmt.Errorf("extract: item selector %q: %w", itemCSS, err)
	}
	items := root.Find(itemCSS)
	if items.Length() == 0 {
		return nil, &NoItemsError{Selector: itemCSS}
	}
	out := make([]Record, 0, items.Length())
	var err error
	items.EachWithBreak(func(i int, item *goquery.Selection) bool {
		var rec Record
		rec, err = s.extract(item, i)
		out = append(out, rec)
		return err == nil
	})
	return out, err
}

func (s Set) extract(root *goquery.Selection, item int) (Record, error) {
	rec := Record{}
	var missing []string
	for _, f := range s.Fields {
		if v, ok := first(root, f.Selectors); ok {
			rec[f.Name] = v
		} else if f.Required {
			missing = append(missing, f.Name)
		}
	}
	if len(missing) > 0 {
		return rec, &MissingFieldError{Fields: missing, Item: item}
	}
	return rec, nil
}

// first returns the first non-empty value any selector yields.
func first(root *goquery.Selection, sels []Selector) (string, bool) {
	for _, sel := range sels {
		match := root.Find(sel.CSS).First()
		if match.Length() == 0 {
			continue
		}
		var v string
		if sel.Attr == "" {
			v = strings.Join(strings.Fields(match.Text()), " ")
		} else {
			v, _ = match.Attr(sel.Attr)
			v = strings.TrimSpace(v)
		}
		if v != "" {
			return v, true
		}
	}
	return "", false
}
