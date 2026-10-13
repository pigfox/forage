package extract

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
)

// product is the same set used against the old and new markup below.
var product = Set{Fields: []Field{
	{Name: "title", Required: true, Selectors: []Selector{Text("h1.product-title"), Text("[data-testid=title]")}},
	{Name: "price", Required: true, Selectors: []Selector{Text(".price-now"), Attr("meta[itemprop=price]", "content")}},
	{Name: "image", Selectors: []Selector{Attr("img.hero", "src")}},
	{Name: "rating", Selectors: []Selector{Text(".stars")}},
}}

const oldMarkup = `<html><body>
<h1 class="product-title">  Blue
   Kettle </h1>
<span class="price-now">$19.99</span>
<img class="hero" src=" /k.jpg ">
</body></html>`

// newMarkup is the same page after a redesign: the title and price moved,
// so only the fallback selectors find them.
const newMarkup = `<html><head><meta itemprop="price" content="19.99"></head><body>
<h2 data-testid="title">Blue Kettle</h2>
<span class="price-now">   </span>
</body></html>`

// brokenMarkup lost the price entirely.
const brokenMarkup = `<html><body><h1 class="product-title">Blue Kettle</h1></body></html>`

func TestExtractWithPrimarySelectors(t *testing.T) {
	rec, err := product.ExtractHTML(strings.NewReader(oldMarkup))
	if err != nil {
		t.Fatal(err)
	}
	want := Record{"title": "Blue Kettle", "price": "$19.99", "image": "/k.jpg"}
	if !reflect.DeepEqual(rec, want) {
		t.Fatalf("got %v, want %v", rec, want)
	}
}

func TestExtractFallsBackWhenMarkupChanges(t *testing.T) {
	rec, err := product.ExtractHTML(strings.NewReader(newMarkup))
	if err != nil {
		t.Fatal(err)
	}
	want := Record{"title": "Blue Kettle", "price": "19.99"}
	if !reflect.DeepEqual(rec, want) {
		t.Fatalf("got %v, want %v", rec, want)
	}
}

func TestExtractFailsLoudlyOnMissingField(t *testing.T) {
	rec, err := product.ExtractHTML(strings.NewReader(brokenMarkup))
	var mf *MissingFieldError
	if !errors.As(err, &mf) || !errors.Is(err, ErrMissingField) {
		t.Fatalf("want *MissingFieldError, got %v", err)
	}
	if !reflect.DeepEqual(mf.Fields, []string{"price"}) || mf.Item != -1 {
		t.Fatalf("error names %v item %d", mf.Fields, mf.Item)
	}
	if !strings.Contains(err.Error(), `"price"`) || strings.Contains(err.Error(), "item") {
		t.Fatalf("message %q", err)
	}
	if rec["title"] != "Blue Kettle" {
		t.Fatalf("partial record lost the fields it found: %v", rec)
	}
	if errors.Is(err, ErrNoItems) {
		t.Fatal("missing field matched ErrNoItems")
	}
}

func TestExtractNamesEveryMissingField(t *testing.T) {
	_, err := product.ExtractHTML(strings.NewReader(`<p>nothing here</p>`))
	if err == nil || err.Error() != `extract: required field "title", "price" matched none of its selectors` {
		t.Fatalf("got %v", err)
	}
}

func TestExtractFromSelection(t *testing.T) {
	doc, err := Parse(strings.NewReader(oldMarkup))
	if err != nil {
		t.Fatal(err)
	}
	rec, err := product.Extract(doc.Find("body"))
	if err != nil || rec["price"] != "$19.99" {
		t.Fatalf("got %v, %v", rec, err)
	}
	if _, err := (Set{Fields: []Field{{Name: ""}}}).Extract(doc.Selection); err == nil {
		t.Fatal("invalid set accepted")
	}
}

func TestExtractAll(t *testing.T) {
	listing := `<ul>
<li class="card"><h1 class="product-title">A</h1><span class="price-now">1</span></li>
<li class="card"><h1 class="product-title">B</h1><span class="price-now">2</span><span class="stars">4.5</span></li>
</ul>`
	doc, _ := Parse(strings.NewReader(listing))
	recs, err := product.ExtractAll(doc.Selection, "li.card")
	if err != nil {
		t.Fatal(err)
	}
	want := []Record{{"title": "A", "price": "1"}, {"title": "B", "price": "2", "rating": "4.5"}}
	if !reflect.DeepEqual(recs, want) {
		t.Fatalf("got %v", recs)
	}

	broken := strings.Replace(listing, `<span class="price-now">2</span>`, "", 1)
	doc, _ = Parse(strings.NewReader(broken))
	recs, err = product.ExtractAll(doc.Selection, "li.card")
	var mf *MissingFieldError
	if !errors.As(err, &mf) || mf.Item != 1 || !strings.Contains(err.Error(), "in item 1") {
		t.Fatalf("got %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("returned %d records, want the two read before stopping", len(recs))
	}

	_, err = product.ExtractAll(doc.Selection, "div.gone")
	var ni *NoItemsError
	if !errors.As(err, &ni) || !errors.Is(err, ErrNoItems) || ni.Selector != "div.gone" ||
		!strings.Contains(err.Error(), `"div.gone" matched nothing`) {
		t.Fatalf("got %v", err)
	}
	if errors.Is(err, ErrMissingField) {
		t.Fatal("no items matched ErrMissingField")
	}
	if _, err := product.ExtractAll(doc.Selection, "li[["); err == nil {
		t.Fatal("invalid item selector accepted")
	}
	if _, err := (Set{}).ExtractAll(doc.Selection, "li"); err != nil {
		t.Fatalf("empty set: %v", err)
	}
	if _, err := (Set{Fields: []Field{{Name: "x"}}}).ExtractAll(doc.Selection, "li"); err == nil {
		t.Fatal("invalid set accepted")
	}
}

func TestValidate(t *testing.T) {
	cases := map[string]Set{
		"no name":      {Fields: []Field{{Selectors: []Selector{Text("p")}}}},
		"duplicate":    {Fields: []Field{{Name: "a", Selectors: []Selector{Text("p")}}, {Name: "a", Selectors: []Selector{Text("p")}}}},
		"no selectors": {Fields: []Field{{Name: "a"}}},
		"bad css":      {Fields: []Field{{Name: "a", Selectors: []Selector{Text("p[[")}}}},
	}
	for name, s := range cases {
		if err := s.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if _, err := s.ExtractHTML(strings.NewReader("<p>x</p>")); err == nil {
			t.Errorf("%s: ExtractHTML accepted", name)
		}
	}
	if err := product.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestParseError(t *testing.T) {
	if _, err := Parse(iotest.ErrReader(errors.New("disk on fire"))); err == nil {
		t.Fatal("read error swallowed")
	}
	if _, err := product.ExtractHTML(iotest.ErrReader(errors.New("disk on fire"))); err == nil {
		t.Fatal("read error swallowed by ExtractHTML")
	}
	if _, err := product.ExtractAllHTML(iotest.ErrReader(errors.New("disk on fire")), "li"); err == nil {
		t.Fatal("read error swallowed by ExtractAllHTML")
	}
}

func TestExtractAllHTML(t *testing.T) {
	recs, err := product.ExtractAllHTML(strings.NewReader(
		`<div class="card"><h1 class="product-title">A</h1><span class="price-now">1</span></div>`), "div.card")
	if err != nil || len(recs) != 1 || recs[0]["title"] != "A" {
		t.Fatalf("got %v, %v", recs, err)
	}
}

func TestSelectorString(t *testing.T) {
	if Text("h1").String() != "h1" || Attr("a", "href").String() != "a@href" {
		t.Fatal("selector rendering")
	}
}
