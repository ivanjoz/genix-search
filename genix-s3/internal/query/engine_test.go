package query

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ivanjoz/genix-search/genix-s3/internal/blob"
	"github.com/ivanjoz/genix-search/genix-s3/internal/bucket"
	"github.com/ivanjoz/genix-search/genix-s3/internal/collection"
	"github.com/ivanjoz/genix-search/genix-s3/internal/docid"
	"github.com/ivanjoz/genix-search/genix-s3/internal/key5"
	"github.com/ivanjoz/genix-search/genix-s3/internal/layout"
	"github.com/ivanjoz/genix-search/genix-s3/internal/normalize"
)

type fixture struct {
	store *blob.Counting
	col   layout.Collection
	norm  *normalize.Normalizer
	w     *collection.Collection
}

// testOptions always builds the index (MinIndexDocs 1) and does not space
// compactions: the tests that race queries with compactions set it.
func testOptions() collection.Options {
	opts := collection.DefaultOptions()
	opts.MinIndexDocs = 1
	opts.CompactSpacing = 0

	return opts
}

func newFixture(t testing.TB, norm *normalize.Normalizer, docs []collection.Doc) *fixture {
	t.Helper()

	return newFixtureOpts(t, norm, docs, testOptions())
}

func newFixtureOpts(t testing.TB, norm *normalize.Normalizer, docs []collection.Doc, opts collection.Options) *fixture {
	t.Helper()

	return newFixtureGrouped(t, norm, docs, opts, layout.GroupingNone)
}

func newFixtureGrouped(t testing.TB, norm *normalize.Normalizer, docs []collection.Doc, opts collection.Options, g *layout.Grouping) *fixture {
	t.Helper()

	fs, err := blob.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	col, err := layout.New("genix/", "test", "default")
	if err != nil {
		t.Fatal(err)
	}

	col = col.With(g)

	f := &fixture{store: &blob.Counting{Blob: fs}, col: col, norm: norm}
	f.w = collection.New(f.store, col, norm, opts)

	if _, err := f.w.Init(context.Background(), docs); err != nil {
		t.Fatal(err)
	}

	return f
}

func (f *fixture) engine(opts Options) *Engine {
	return New(f.store, f.col, f.norm, opts)
}

func ids(hits []Hit) []uint32 {
	out := make([]uint32, len(hits))
	for i, h := range hits {
		out[i] = h.ID
	}

	return out
}

// keys are the document keys of hits, in order.
func keys(hits []Hit) []docid.Key {
	out := make([]docid.Key, len(hits))
	for i, h := range hits {
		out[i] = docid.New(h.OriginID, h.ID)
	}

	return out
}

var smallDocs = []collection.Doc{
	{ID: 900001, Text: "Polo Spiderman rojo talla M"},
	{ID: 17, Text: "Polo rojo básico"},
	{ID: 4000000000, Text: "Polera Spiderman azul"},
	{ID: 3, Text: "Pollo asado 1 kg"},
	{ID: 250, Text: "Chocolate negro 70% cacao"},
	{ID: 251, Text: "Chocolatera eléctrica 500 ml"},
	{ID: 252, Text: "Agua mineral 500ml pack 6"},
	{ID: 253, Text: "Agua mineral 5 l"},
	{ID: 254, Text: "Piña en almíbar"},
}

func search(t *testing.T, e *Engine, query string, fuzzy bool) Response {
	t.Helper()

	resp, err := e.Search(context.Background(), Request{Query: query, Limit: 10, Fuzzy: fuzzy})
	if err != nil {
		t.Fatalf("%q: %v", query, err)
	}

	return resp
}

func TestSearchBasics(t *testing.T) {
	f := newFixture(t, normalize.Default, smallDocs)
	e := f.engine(DefaultOptions())

	cases := []struct {
		query string
		fuzzy bool
		first uint32
		has   []uint32
		not   []uint32
	}{
		{query: "polo spiderman rojo", first: 900001, has: []uint32{17, 4000000000}},
		{query: "chocolate", first: 250, has: []uint32{251}},            // same key, other tail: after
		{query: "chocolatera", first: 251, has: []uint32{250}},          // and the other way round
		{query: "agua 500 ml", first: 252, has: []uint32{251, 253}},     // 500ml is 500 ml
		{query: "pol", first: 3, has: []uint32{17, 900001, 4000000000}}, // a tie: by ID
		{query: "agua 50", first: 252},                                  // numeric prefix: 50 → 500
		{query: "spidreman", fuzzy: true, first: 900001},                // typo after the first two letters
		{query: "pina", first: 254},                                     // ñ folds to n by default
		{query: "spiderman*", first: 900001, not: []uint32{17, 3}},      // explicit prefix is required
	}

	for _, c := range cases {
		resp := search(t, e, c.query, c.fuzzy)
		got := ids(resp.Hits)

		if len(got) == 0 || got[0] != c.first {
			t.Errorf("%q: hits %v, want %d first", c.query, resp.Hits, c.first)

			continue
		}

		for _, id := range c.has {
			if !slices.Contains(got, id) {
				t.Errorf("%q: %d missing from %v", c.query, id, got)
			}
		}

		for _, id := range c.not {
			if slices.Contains(got, id) {
				t.Errorf("%q: %d should not be in %v", c.query, id, got)
			}
		}
	}

	// A typo in the first two letters is never matched: another bucket.
	if got := search(t, e, "psiderman", true).Hits; len(got) != 0 {
		t.Errorf("psiderman matched %v", got)
	}
}

// listsInDB keeps every list of two postings or more in the .db.
func listsInDB() collection.Options {
	opts := testOptions()
	opts.Params.InlineSlot, opts.Params.InlineBudget = 0, 0

	return opts
}

// TestBudget: an expansion over the budget is cut and flagged, but a term
// without an exact key still reads its best key.
func TestBudget(t *testing.T) {
	docs := append(slices.Clone(smallDocs), collection.Doc{ID: 60, Text: "Polar azul"}, collection.Doc{ID: 61, Text: "Polar verde"})
	f := newFixtureOpts(t, normalize.Default, docs, listsInDB())
	opts := DefaultOptions()
	opts.PrefixBudget = 1
	e := f.engine(opts)

	// polar and polo have lists in the .db (2 documents each, polar first by
	// key): only polar is read, forced. pollo and polera cost nothing.
	resp := search(t, e, "pol", false)
	got := ids(resp.Hits)

	if !resp.Stats.Approx || !slices.Contains(got, 60) || !slices.Contains(got, 3) || slices.Contains(got, 17) {
		t.Errorf("pol with a 1-byte budget: %v, approx %v", got, resp.Stats.Approx)
	}

	resp = search(t, e, "spidermn", true)
	if len(resp.Hits) == 0 || resp.Hits[0].ID != 900001 {
		t.Errorf("spidermn with a 1-byte budget: %v", resp.Hits)
	}
}

// TestOrigins: the same ID in two origins is two documents. Every hit
// carries its origin, and a write or a delete of one leaves the other, in
// p.log and in the index.
func TestOrigins(t *testing.T) {
	ctx := context.Background()
	docs := []collection.Doc{
		{OriginID: 1, ID: 7, Text: "Nike"},
		{OriginID: 2, ID: 7, Text: "Zapatilla Nike Air"},
		{OriginID: 2, ID: 8, Text: "Polo Adidas"},
		{OriginID: 255, ID: 4000000000, Text: "Tienda Nike"},
	}

	for _, minIndex := range []int{1, 100} {
		opts := testOptions()
		opts.MinIndexDocs = minIndex
		f := newFixtureOpts(t, normalize.Default, docs, opts)
		e := f.engine(DefaultOptions())

		check := func(step string, want ...docid.Key) {
			t.Helper()

			if got := keys(search(t, e, "nike", false).Hits); !slices.Equal(got, want) {
				t.Fatalf("min %d, %s: nike %v, want %v", minIndex, step, got, want)
			}
		}

		check("built", docid.New(1, 7), docid.New(2, 7), docid.New(255, 4000000000))

		if _, err := f.w.Apply(ctx, []collection.Doc{{OriginID: 3, ID: 7, Text: "Nike"}}, []collection.Ref{{OriginID: 1, ID: 7}}); err != nil {
			t.Fatal(err)
		}

		check("pending", docid.New(3, 7), docid.New(2, 7), docid.New(255, 4000000000))

		if _, err := f.w.Compact(ctx); err != nil {
			t.Fatal(err)
		}

		check("compacted", docid.New(3, 7), docid.New(2, 7), docid.New(255, 4000000000))
	}
}

// TestLetters: a one-letter word is a continuation of the words before it in
// the document, found after any word of the query, with no bucket of its own.
// The stopwords flag makes "a" a letter like any other.
func TestLetters(t *testing.T) {
	ctx := context.Background()
	docs := []collection.Doc{
		{ID: 1, Text: "Polo rojo M"},
		{ID: 2, Text: "M polo rojo"},
		{ID: 3, Text: "Polo azul L"},
		{ID: 4, Text: "Salón A"},
	}

	type hit struct{ id, coverage uint32 }

	top := func(e *Engine, q string) []hit {
		t.Helper()

		var out []hit
		for _, h := range search(t, e, q, false).Hits {
			out = append(out, hit{h.ID, h.Coverage})
		}

		return out
	}

	f := newFixture(t, normalize.Default, docs)
	e := f.engine(DefaultOptions())

	cases := map[string][]hit{
		"polo m":      {{1, 2}, {2, 1}, {3, 1}},
		"m polo":      {{1, 2}, {2, 1}, {3, 1}}, // the letter goes after the word
		"rojo m":      {{1, 2}, {2, 1}},
		"polo rojo m": {{1, 3}, {2, 2}, {3, 1}},
		"azul l":      {{3, 2}},
		"m":           nil,      // no word to continue
		"salon a":     {{4, 1}}, // a stopword
	}

	for q, want := range cases {
		if got := top(e, q); !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", q, got, want)
		}
	}

	if _, _, err := f.store.Get(ctx, f.col.Idx(key5.FromToken("m").Key.Slot())); err == nil {
		t.Error("m0.idx exists: a letter got a bucket of its own")
	}

	keep := normalize.Default.WithStopwords(true)
	fk := newFixture(t, keep, docs)

	if got := top(fk.engine(DefaultOptions()), "salon a"); !slices.Equal(got, []hit{{4, 2}}) {
		t.Errorf("salon a, keeping stopwords: %v", got)
	}

	// Indexer and searcher must agree on the flag.
	other := New(fk.store, fk.col, normalize.Default, DefaultOptions())
	if _, err := other.Search(ctx, Request{Query: "salon"}); err == nil {
		t.Error("a searcher that drops stopwords read a collection that keeps them")
	}
}

func TestExtraLetters(t *testing.T) {
	norm, err := normalize.New([2]rune{'ñ', 0})
	if err != nil {
		t.Fatal(err)
	}

	docs := []collection.Doc{{ID: 1, Text: "Piña en almíbar"}, {ID: 2, Text: "Pinna marina"}, {ID: 3, Text: "Campaña"}, {ID: 4, Text: "Campana"}}
	f := newFixture(t, norm, docs)

	if got := ids(search(t, f.engine(DefaultOptions()), "piña", false).Hits); !slices.Equal(got, []uint32{1}) {
		t.Errorf("piña: %v", got)
	}

	if got := ids(search(t, f.engine(DefaultOptions()), "campaña", false).Hits); !slices.Equal(got, []uint32{3}) {
		t.Errorf("campaña: %v", got)
	}

	// An engine with another configuration refuses the collection.
	other := New(f.store, f.col, normalize.Default, DefaultOptions())
	if _, err := other.Search(context.Background(), Request{Query: "pina"}); err == nil {
		t.Error("an engine with other extra letters read the collection")
	}
}

// TestNearWords: a word finds those with 1 or 2 letters more or fewer at the
// end, below the word itself, wherever it is in the
// query.
func TestNearWords(t *testing.T) {
	docs := []collection.Doc{
		{ID: 1, Text: "Bolsa de basura"},
		{ID: 2, Text: "Bolsas basura grandes"},
		{ID: 3, Text: "Pan de molde"},
		{ID: 4, Text: "Panes integrales"},
		{ID: 5, Text: "Tomate frito"},
		{ID: 6, Text: "Tomates cherry"},
		{ID: 7, Text: "Salsa de tomate"},
		{ID: 8, Text: "Sal fina"},
		{ID: 9, Text: "Galleta maría"},
		{ID: 10, Text: "Galletas chocolate"},
		{ID: 11, Text: "Bolsitas de té"},
		{ID: 12, Text: "Galletones de avena"},
	}

	f := newFixture(t, normalize.Default, docs)
	e := f.engine(DefaultOptions())

	cases := map[string][]uint32{
		"bolsas basura":     {2, 1},    // bolsa: one letter fewer
		"bolsa basura":      {1, 2},    // bolsas: one more, though bolsa is not the last word
		"bolsas":            {2, 1},    // bolsitas is 2 letters past bolsa, 3 past bolsas
		"pan molde":         {3, 4},    // panes
		"panes":             {4, 3},    // pan: two fewer
		"tomates":           {6, 5, 7}, // tomate first in 5, second in 7
		"galleta chocolate": {10, 9},   // galletas has 8 letters and no tail: whole
		"sal fina":          {8},       // salsa: 2 more letters, not "es"
		"galletones":        {12},      // galleta is 3 letters short
		"bolsas grandes":    {2, 1},
	}

	for q, want := range cases {
		if got := ids(search(t, e, q, false).Hits); !slices.Equal(got, want) {
			t.Errorf("%q: %v, want %v", q, got, want)
		}
	}

	// The exact word earns more than a near one.
	hits := search(t, e, "bolsas", false).Hits
	if len(hits) == 2 && hits[0].Score <= hits[1].Score {
		t.Errorf("bolsas: exact %d, near %d", hits[0].Score, hits[1].Score)
	}
}

// TestStem: with Request.Stem a word also finds the words of its root, below
// the word itself; without it, nothing changes.
func TestStem(t *testing.T) {
	docs := []collection.Doc{
		{ID: 1, Text: "Conteo de flores"},
		{ID: 2, Text: "Día a contar"},
		{ID: 3, Text: "Contaminación física"},
		{ID: 4, Text: "Medición de humedad"},
		{ID: 5, Text: "Flores por planta"},
		{ID: 6, Text: "Control de plagas"},
		{ID: 7, Text: "Consumo de agua"},
	}

	f := newFixture(t, normalize.Default, docs)
	e := f.engine(DefaultOptions())

	stem := func(q string) []Hit {
		t.Helper()

		resp, err := e.Search(context.Background(), Request{Query: q, Limit: 10, Stem: true})
		if err != nil {
			t.Fatalf("%q: %v", q, err)
		}

		return resp.Hits
	}

	// Without Stem, contar does not find conteo, nor medir medición.
	if got := ids(search(t, e, "contar flores", false).Hits); got[0] == 1 {
		t.Errorf("contar flores without stem: %v", got)
	}

	if got := search(t, e, "medir", false).Hits; len(got) != 0 {
		t.Errorf("medir without stem: %v", got)
	}

	if got := ids(stem("contar flores")); got[0] != 1 {
		t.Errorf("contar flores: %v, want 1 first", got)
	}

	if got := ids(stem("flores contar")); got[0] != 1 {
		t.Errorf("flores contar: %v, want 1 first", got)
	}

	if got := ids(stem("medir")); !slices.Equal(got, []uint32{4}) {
		t.Errorf("medir: %v, want [4]", got)
	}

	// The word itself first; then its root (cont…), never con… alone.
	got := ids(stem("contar"))
	if got[0] != 2 || !slices.Contains(got, 1) || !slices.Contains(got, 3) || !slices.Contains(got, 6) || slices.Contains(got, 7) {
		t.Errorf("contar: %v, want 2 first, then 1, 3 and 6, not 7", got)
	}
}

// TestRepeatedWords: a word typed twice counts once.
func TestRepeatedWords(t *testing.T) {
	docs := []collection.Doc{{ID: 1, Text: "Polo rojo"}, {ID: 2, Text: "Polo azul"}, {ID: 3, Text: "Camisa roja"}}
	e := newFixture(t, normalize.Default, docs).engine(DefaultOptions())

	for twice, once := range map[string]string{"polo polo": "polo", "polo rojo rojo": "polo rojo", "rojo polo rojo": "rojo polo"} {
		a, b := search(t, e, twice, false).Hits, search(t, e, once, false).Hits
		if !slices.Equal(a, b) {
			t.Errorf("%q: %v; %q: %v", twice, a, once, b)
		}
	}
}

// TestQueryFirstWord: the first word typed leads; it earns QueryFirstWord.
func TestQueryFirstWord(t *testing.T) {
	docs := []collection.Doc{{ID: 1, Text: "Pack cafe"}, {ID: 2, Text: "Pack miel"}}
	e := newFixture(t, normalize.Default, docs).engine(DefaultOptions())

	for query, first := range map[string]uint32{"cafe miel": 1, "miel cafe": 2} {
		hits := search(t, e, query, false).Hits
		if len(hits) != 2 || hits[0].ID != first || hits[0].Score-hits[1].Score != QueryFirstWord {
			t.Errorf("%q: %v", query, hits)
		}
	}
}

// TestGroupCountsOnce: the words of the query that the document's group
// matched count once, by the text or by the group,
// and the group never lowers a score.
func TestGroupCountsOnce(t *testing.T) {
	docs := []collection.Doc{
		{ID: 1, Text: "Crema corporal", Group: "Cuidado corporal"},
		{ID: 2, Text: "Crema hidratante", Group: "Cuidado corporal"},
		{ID: 3, Text: "Aceite de girasol", Group: "Aceite"},
		{ID: 4, Text: "Aceite de girasol", Group: "Aceite, vinagre y sal"},
		{ID: 5, Text: "Aceite de girasol"},
		{ID: 6, Text: "Aceite corporal"},
	}

	e := newFixture(t, normalize.Default, docs).engine(DefaultOptions())

	// corporal was typed as the group, which both have: hidratante decides.
	// Counting corporal twice, they tied.
	if got := ids(search(t, e, "hidratante cuidado corporal", false).Hits); len(got) == 0 || got[0] != 2 {
		t.Errorf("hidratante cuidado corporal: %v", got)
	}

	// The whole query is the group: the name saying it too counts.
	score := map[uint32]uint32{}
	for _, h := range search(t, e, "cuidado corporal", false).Hits {
		score[h.ID] = h.Score
	}

	if score[1] <= score[6] || score[1] <= score[2] {
		t.Errorf("cuidado corporal: %v", score)
	}

	// With girasol besides, the group aceite explains a word the name
	// already has: no more, no less.
	hits := search(t, e, "aceite girasol", false).Hits
	if len(hits) < 3 || hits[0].Score != hits[1].Score || hits[1].Score != hits[2].Score {
		t.Errorf("aceite girasol: %v", hits)
	}
}

// TestRoundsAndRequests: cold, p.log and the .idx of every bucket in one
// round, the .db in a second if a list is there; warm, one round.
func TestRoundsAndRequests(t *testing.T) {
	for _, inDB := range []bool{false, true} {
		opts := testOptions()
		if inDB {
			opts = listsInDB()
		}

		f := newFixtureOpts(t, normalize.Default, smallDocs, opts)
		e := f.engine(DefaultOptions())

		cold := search(t, e, "polo spiderman rojo", false)
		warm := search(t, e, "polo spiderman rojo", false)

		// po, sp, ro.
		wantRounds, wantRequests := 1, 4
		if inDB {
			wantRounds, wantRequests = 2, 7 // and po.db, sp.db, ro.db
		}

		if cold.Stats.Rounds != wantRounds || cold.Stats.Requests != wantRequests {
			t.Errorf("in .db %v: cold %d rounds %d requests, want %d and %d", inDB, cold.Stats.Rounds, cold.Stats.Requests, wantRounds, wantRequests)
		}

		wantWarm := 1
		if inDB {
			wantWarm = 4
		}

		if warm.Stats.Rounds != 1 || warm.Stats.Requests != wantWarm || !warm.Stats.Warm {
			t.Errorf("in .db %v: warm %d rounds %d requests (warm %v), want 1 and %d", inDB, warm.Stats.Rounds, warm.Stats.Requests, warm.Stats.Warm, wantWarm)
		}

		if !slices.Equal(ids(cold.Hits), ids(warm.Hits)) {
			t.Errorf("cold and warm results differ")
		}

		t.Logf("in .db %v: cold %d rounds %d requests %d B (.idx %d B) · warm %d requests %d B (p.log %d B)",
			inDB, cold.Stats.Rounds, cold.Stats.Requests, cold.Stats.Bytes, cold.Stats.IdxBytes, warm.Stats.Requests, warm.Stats.Bytes, warm.Stats.LogBytes)
	}
}

func TestOverlayAndCompaction(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, normalize.Default, smallDocs)
	e := f.engine(DefaultOptions())

	search(t, e, "polo", false)

	if _, err := f.w.Put(ctx, []collection.Doc{{ID: 77, Text: "Polo Spiderman rojo y azul"}, {ID: 17, Text: "Gorra verde"}}); err != nil {
		t.Fatal(err)
	}

	if _, err := f.w.Delete(ctx, collection.Ref{ID: 900001}); err != nil {
		t.Fatal(err)
	}

	check := func(stage string) {
		got := ids(search(t, e, "polo spiderman rojo", false).Hits)
		if len(got) == 0 || got[0] != 77 || slices.Contains(got, 900001) || slices.Contains(got, 17) {
			t.Errorf("%s: %v", stage, got)
		}

		if got := ids(search(t, e, "gorra", false).Hits); !slices.Equal(got, []uint32{17}) {
			t.Errorf("%s: gorra %v", stage, got)
		}
	}

	check("overlay")

	res, err := f.w.Compact(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// Rewritten: the buckets of the old and new words of 77, 17 and 900001,
	// and nothing else. The M of 900001 has no bucket: it was talla›m,
	// rojo›m… in the buckets of its host words.
	want := map[string]bool{}
	for _, w := range []string{"polo", "spiderman", "rojo", "azul", "gorra", "verde", "basico", "talla"} {
		want[layout.BucketName(key5.FromToken(w).Key.Slot())] = true
	}

	if res.Seq != 3 || res.Ops != 3 || res.Full || res.Buckets != len(want) {
		t.Fatalf("compaction %+v, want %d buckets", res, len(want))
	}

	check("after compaction") // the engine had the old buckets cached

	if resp := search(t, e, "polo", false); resp.Seq != 3 || resp.Stats.LogEntries != 0 {
		t.Errorf("after compaction: seq %d, %d log entries", resp.Seq, resp.Stats.LogEntries)
	}

	// Gorra goes: its bucket becomes a tombstone, then goes away with the
	// next compaction.
	if _, err := f.w.Delete(ctx, collection.Ref{ID: 17}); err != nil {
		t.Fatal(err)
	}

	if _, err := f.w.Compact(ctx); err != nil {
		t.Fatal(err)
	}

	if got := search(t, e, "gorra", false).Hits; len(got) != 0 {
		t.Errorf("gorra after its delete: %v", got)
	}

	if _, err := f.w.Put(ctx, []collection.Doc{{ID: 5, Text: "Zapato"}}); err != nil {
		t.Fatal(err)
	}

	if _, err := f.w.Compact(ctx); err != nil {
		t.Fatal(err)
	}

	if _, _, err := f.store.Get(ctx, f.col.Idx(key5.FromToken("gorra").Key.Slot())); err == nil {
		t.Error("the tombstone of go was not deleted")
	}

	check2 := ids(search(t, e, "polo spiderman rojo", false).Hits)
	if len(check2) == 0 || check2[0] != 77 {
		t.Errorf("after the third compaction: %v", check2)
	}
}

// TestLogOnly: under MinIndexDocs there is no index and a query reads only
// p.log; growing past it builds the index, shrinking below drops it, and the
// answers match the reference at every stage.
func TestLogOnly(t *testing.T) {
	ctx := context.Background()
	opts := testOptions()
	opts.MinIndexDocs = 100
	f := newFixtureOpts(t, normalize.Default, smallDocs, opts)
	e := f.engine(DefaultOptions())

	state := map[docid.Key]string{}
	for _, d := range smallDocs {
		state[d.Key()] = d.Text
	}

	base := maps.Clone(state)
	queries := []string{"polo spiderman rojo", "chocolate", "agua 500 ml", "pol", "agua 50", "spiderman*", "pina", "m talla", "talla m"}

	check := func(stage string, logOnly bool) {
		t.Helper()

		dict := base
		if logOnly {
			dict = state
		}

		ref := newReference(normalize.Default, textDocs(dict), textDocs(state), nil, 0)

		for _, q := range queries {
			resp := search(t, e, q, false)
			if resp.Stats.LogOnly != logOnly {
				t.Fatalf("%s: %q answered with LogOnly %v", stage, q, resp.Stats.LogOnly)
			}

			if want := ref.top(Parse(normalize.Default, q), 0, 10, false); !slices.Equal(resp.Hits, want) {
				t.Fatalf("%s: %q\n engine %v\n ref    %v", stage, q, resp.Hits, want)
			}
		}

		// Typos too: only the terms nobody has.
		if resp := search(t, e, "spidreman rojo", true); len(resp.Hits) == 0 || resp.Hits[0].Coverage != 2 {
			t.Fatalf("%s: spidreman rojo %v", stage, resp.Hits)
		}
	}

	if _, _, err := f.store.Get(ctx, f.col.Tokens()); err == nil {
		t.Fatal("an index was built for 9 documents")
	}

	check("9 documents", true)

	var res collection.CompactResult

	for i := range 95 {
		id := uint32(5000 + i)
		text := fmt.Sprintf("Polo básico color %d talla m", i)
		state[docid.Key(id)] = text

		put, err := f.w.Put(ctx, []collection.Doc{{ID: id, Text: text}})
		if err != nil {
			t.Fatal(err)
		}

		if put.CompactRequested {
			if res, err = f.w.Compact(ctx); err != nil {
				t.Fatal(err)
			}

			base = maps.Clone(state)

			if res.Indexed && len(state) < 100 {
				t.Fatalf("indexed with %d documents", len(state))
			}
		}

		if i == 40 {
			check("50 documents with pending writes", true)
		}
	}

	// The 100th document asked for the compaction that built the index.
	if !res.Indexed || !res.Full || len(state) != 104 {
		t.Fatalf("after 104 documents: compaction %+v", res)
	}

	check("104 documents, indexed", false)

	// Deletes below the threshold drop the index.
	for i := range 10 {
		id := uint32(5000 + i)
		delete(state, docid.Key(id))

		if _, err := f.w.Delete(ctx, collection.Ref{ID: id}); err != nil {
			t.Fatal(err)
		}
	}

	check("94 documents pending, still indexed", false)

	if res, err := f.w.Compact(ctx); err != nil || res.Indexed || res.Docs != 94 {
		t.Fatalf("compaction to 94 documents: %+v %v", res, err)
	}

	base = maps.Clone(state)
	check("94 documents, index dropped", true) // the engine had buckets cached

	// The buckets are kept for queries in flight, and deleted by the next
	// compaction.
	if _, _, err := f.store.Get(ctx, f.col.Tokens()); err != nil {
		t.Fatal("tokens deleted while queries may still read the index")
	}

	state[42] = "Gorra verde"
	if _, err := f.w.Put(ctx, []collection.Doc{{ID: 42, Text: "Gorra verde"}}); err != nil {
		t.Fatal(err)
	}

	if _, err := f.w.Compact(ctx); err != nil {
		t.Fatal(err)
	}

	base = maps.Clone(state)

	if _, _, err := f.store.Get(ctx, f.col.Tokens()); err == nil {
		t.Error("the dropped index was not deleted")
	}

	if _, _, err := f.store.Get(ctx, f.col.Idx(key5.FromToken("polo").Key.Slot())); err == nil {
		t.Error("po.idx was not deleted")
	}

	check("95 documents after another compaction", true)

	// Growing again, in another origin, builds the index in a new epoch.
	for i := range 10 {
		id := uint32(9000 + i)
		state[docid.New(4, id)] = "Zapato rojo"

		if _, err := f.w.Put(ctx, []collection.Doc{{OriginID: 4, ID: id, Text: "Zapato rojo"}}); err != nil {
			t.Fatal(err)
		}
	}

	res2, err := f.w.Compact(ctx)
	if err != nil || !res2.Indexed || res2.Epoch <= res.Epoch {
		t.Fatalf("compaction to 105 documents: %+v %v", res2, err)
	}

	base = maps.Clone(state)
	check("105 documents, indexed again", false)
}

// TestConcurrent runs searches in parallel with appends and compactions,
// with a cache small enough to be reset all the time, and with the
// compactions spaced as the design needs.
func TestConcurrent(t *testing.T) {
	ctx := context.Background()
	opts := listsInDB()
	opts.CompactSpacing = 60 * time.Millisecond
	f := newFixtureOpts(t, normalize.Default, smallDocs, opts)

	eopts := DefaultOptions()
	eopts.CacheBytes = 64
	eopts.RoundLimit = 30 * time.Millisecond
	e := f.engine(eopts)

	stop := make(chan struct{})
	writerDone := make(chan error, 1)

	go func() {
		defer close(writerDone)

		for i := range 30 {
			if _, err := f.w.Put(ctx, []collection.Doc{{ID: uint32(1000 + i), Text: "Polo Spiderman edición " + fmt.Sprint(i)}}); err != nil {
				writerDone <- err

				return
			}

			if i%5 == 4 {
				if _, err := f.w.Compact(ctx); err != nil {
					writerDone <- err

					return
				}
			}
		}

		close(stop)
	}()

	var wg sync.WaitGroup

	for range 8 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}

				resp, err := e.Search(ctx, Request{Query: "polo spiderman rojo", Limit: 10, Fuzzy: true})
				if err != nil {
					t.Error(err)

					return
				}

				if len(resp.Hits) == 0 || resp.Hits[0].ID != 900001 {
					t.Errorf("hits %v", resp.Hits)

					return
				}
			}
		})
	}

	wg.Wait()

	if err := <-writerDone; err != nil {
		t.Fatal(err)
	}
}

// bruteWords are the words of the random documents: few, so that lists are
// long and words expand.
var bruteWords = []string{"polo", "polera", "pollo", "spiderman", "rojo", "azul", "chocolate", "chocolatera", "chocolatina",
	"agua", "mineral", "pack", "leche", "entera", "desnatada", "refrigerado", "refrigerante", "x", "l", "m", "ca", "casa", "cama",
	// Words of one root, for Stem: conteo and contadora share "cont" with contar.
	"contar", "conteo", "contadora"}

func bruteText(r *rand.Rand) string {
	n := 1 + r.IntN(12)
	s := ""

	for range n {
		if r.IntN(5) == 0 {
			s += fmt.Sprintf("%d ", r.IntN(2000))
		} else {
			s += bruteWords[r.IntN(len(bruteWords))] + " "
		}
	}

	return s
}

// bruteGroups are the groups of the brute-force documents: some share their
// first words, or their signature ("centro civico" and "cerro civico" do
// not, "centro civico" and "centro civico norte" share a prefix), and some
// words are also words of the texts.
var bruteGroups = []string{"centro civico", "centro civico norte", "centro historico", "cerro civico", "los condes",
	"condes", "villa a", "sector 5", "rio de la plata", "polo norte", "casa azul", "x"}

// bruteGroup is a group for a document, or none: the first groups far more
// often, so that some pass the cap of group words.
func bruteGroup(r *rand.Rand) string {
	if r.IntN(3) == 0 {
		return ""
	}

	return bruteGroups[r.IntN(1+r.IntN(len(bruteGroups)))]
}

func bruteQueries(r *rand.Rand, n int) []string {
	var queries []string

	for range n {
		q := ""
		for range r.IntN(3) {
			q += bruteWords[r.IntN(len(bruteWords))] + " "
		}

		// Some or all words of a group, the last one maybe cut.
		if r.IntN(3) == 0 {
			words := strings.Fields(bruteGroups[r.IntN(len(bruteGroups))])
			from := r.IntN(len(words))
			words = words[from : from+1+r.IntN(len(words)-from)]

			if r.IntN(4) == 0 {
				last := words[len(words)-1]
				words[len(words)-1] = last[:1+r.IntN(len(last))]
			}

			q += strings.Join(words, " ") + " "
		}

		if q == "" {
			q = bruteWords[r.IntN(len(bruteWords))] + " "
		}

		if r.IntN(3) == 0 {
			w := bruteWords[r.IntN(len(bruteWords))]
			q += w[:1+r.IntN(len(w))]
		}

		if r.IntN(4) == 0 {
			q += fmt.Sprint(r.IntN(200))
		}

		queries = append(queries, q)
	}

	return append(queries, "pol", "ca", "c", "chocolat*", "1", "19", "x m l", "chocolate", "chocolatera", "polo", "rojo azul",
		"refrigerado", "refrigerante", "chocolatina leche", "polo polo", "polo pol", "ca casa cama",
		"m polo", "polo rojo m", "m*", "polo m*", "m pol", "x refrigerante refrigerado", "ca m", "l x polo",
		"polo centro civico", "centro civico", "centro civico norte", "civico", "civ", "polo civ", "condes", "los condes",
		"villa a", "sector 5", "rio plata", "polo norte", "casa azul polo", "cerro civico rojo", "centro*", "cent")
}

// TestMatchesBruteForce compares the engine with a ranking of every
// document's tokens by the same rules, with pending p.log ops, under index
// parameters small enough that most words expand: heads, combinations,
// grouped combination blocks and deep pages all take part.
func TestMatchesBruteForce(t *testing.T) {
	small := bucket.Params{MinSplit: 64, ExpandCost: 32, HeadSize: 8, InlineBudget: 64, ComboDictBudget: 16, GroupWordDocs: 5}

	type testCase struct {
		name     string
		params   bucket.Params
		grouping *layout.Grouping
	}

	var cases []testCase

	for _, g := range []*layout.Grouping{layout.GroupingNone, layout.GroupingES100} {
		cases = append(cases,
			testCase{"default", bucket.DefaultParams(), g},
			testCase{"small", small, g},
			testCase{"tiny heads", bucket.Params{MinSplit: 16, ExpandCost: 16, HeadSize: 1, InlineBudget: 0, ComboDictBudget: 4}, g},
		)
	}

	for _, tc := range cases {
		t.Run(tc.grouping.String()+"/"+tc.name, func(t *testing.T) {
			ctx := context.Background()
			r := rand.New(rand.NewPCG(11, 12))

			// Several origins, and IDs from a small range half the time, so
			// that the same ID is a document of more than one origin.
			origins := []uint8{0, 1, 2, 7, 200}
			randomKey := func() docid.Key {
				id := r.Uint32()
				if r.IntN(2) == 0 {
					id = r.Uint32N(1500)
				}

				return docid.New(origins[r.IntN(len(origins))], id)
			}

			doc := func(k docid.Key) collection.Doc {
				return collection.Doc{OriginID: k.Origin(), ID: k.ID(), Text: bruteText(r), Group: bruteGroup(r)}
			}

			var docs []collection.Doc
			used := map[docid.Key]bool{}

			for len(docs) < 3000 {
				if k := randomKey(); !used[k] {
					used[k] = true
					docs = append(docs, doc(k))
				}
			}

			shared := map[uint32]int{}
			for k := range used {
				shared[k.ID()]++
			}

			if n := len(used) - len(shared); n < 100 {
				t.Fatalf("only %d documents share their ID with another origin", n)
			}

			opts := testOptions()
			opts.Params = tc.params
			f := newFixtureGrouped(t, normalize.Default, docs, opts, tc.grouping)

			// With a grouping, buckets of several slots take part.
			multi := 0

			for group := range uint16(tc.grouping.Groups()) {
				data, _, err := f.store.Get(ctx, f.col.Idx(group))
				if err != nil {
					continue
				}

				x, err := bucket.Decode(data, normalize.Default.ID())
				if err != nil {
					t.Fatal(err)
				}

				slots := map[uint16]bool{}
				for _, w := range x.Words {
					slots[w.Key.Slot()] = true
				}

				if len(slots) > 1 {
					multi++
				}
			}

			if (multi > 0) != (tc.grouping != layout.GroupingNone) {
				t.Fatalf("%d buckets of several slots", multi)
			}

			base := map[docid.Key]collection.Doc{}
			for _, d := range docs {
				base[d.Key()] = d
			}

			state := maps.Clone(base)
			pending := map[docid.Key]bool{}

			// Pending ops: new documents, new versions and deletes.
			var puts []collection.Doc
			for i := range 40 {
				k := docs[r.IntN(len(docs))].Key()
				if i%3 == 0 {
					k = randomKey()
				}

				puts = append(puts, doc(k))
				state[k] = puts[len(puts)-1]
				pending[k] = true
			}

			if _, err := f.w.Put(ctx, puts); err != nil {
				t.Fatal(err)
			}

			for range 10 {
				k := docs[r.IntN(len(docs))].Key()
				if _, err := f.w.Delete(ctx, collection.Ref{OriginID: k.Origin(), ID: k.ID()}); err != nil {
					t.Fatal(err)
				}

				delete(state, k)
				pending[k] = true
			}

			ref := newReference(normalize.Default, base, state, pending, tc.params.GroupWordDocs)
			e := f.engine(DefaultOptions())
			e.opts.PrefixBudget = 1 << 40

			var deep, headed, pairs int

			for i, q := range bruteQueries(r, 400) {
				offset := 0
				if i%5 == 0 {
					offset = 10 * r.IntN(6)
				}

				fuzzy := i%7 == 0
				stem := i%3 == 1

				resp, err := e.Search(ctx, Request{Query: q, Limit: 10, Offset: offset, Fuzzy: fuzzy, Stem: stem})
				if err != nil {
					t.Fatalf("%q: %v", q, err)
				}

				parsed := Parse(normalize.Default, q)
				if stem {
					parsed = parsed.WithStem()
				}

				want := ref.top(parsed, offset, 10, fuzzy)
				if !slices.Equal(resp.Hits, want) {
					t.Fatalf("%q offset %d fuzzy %v stem %v:\n engine %v\n brute  %v", q, offset, fuzzy, stem, resp.Hits, want)
				}

				if resp.Stats.Deep > 0 {
					deep++
				}

				if resp.Stats.Heads > 0 {
					headed++
				}

				pairs += resp.Stats.Pairs
			}

			t.Logf("%d queries used heads, %d read a whole list after them; %d combinations read", headed, deep, pairs)

			// And after a compaction, with nothing pending.
			if _, err := f.w.Compact(ctx); err != nil {
				t.Fatal(err)
			}

			ref = newReference(normalize.Default, state, state, nil, tc.params.GroupWordDocs)

			for _, q := range bruteQueries(r, 100) {
				resp := search(t, e, q, false)
				if want := ref.top(Parse(normalize.Default, q), 0, 10, false); !slices.Equal(resp.Hits, want) {
					t.Fatalf("after compaction %q:\n engine %v\n brute  %v", q, resp.Hits, want)
				}
			}
		})
	}
}

// reference ranks every live document by the matching rules, without the
// index; the rarity of a term comes from the dictionary documents, those the
// index was built from. The documents of the index keep the group words of
// the first cap of each group, as the compaction does; those pending in
// p.log keep them all.
type reference struct {
	ids    []docid.Key
	tokens [][]key5.Token
	dict   [][]key5.Token
}

// textDocs are documents of texts alone.
func textDocs(texts map[docid.Key]string) map[docid.Key]collection.Doc {
	docs := make(map[docid.Key]collection.Doc, len(texts))
	for k, text := range texts {
		docs[k] = collection.Doc{OriginID: k.Origin(), ID: k.ID(), Text: text}
	}

	return docs
}

func newReference(norm *normalize.Normalizer, dict, live map[docid.Key]collection.Doc, pending map[docid.Key]bool, cap int) *reference {
	tokensOf := func(d collection.Doc) []key5.Token {
		tokens, err := key5.ReadTokens(collection.New(nil, layout.Collection{}, norm, collection.Options{}).Tokens(d))
		if err != nil {
			panic(err)
		}

		return tokens
	}

	var indexed []bucket.Doc
	for _, k := range slices.Sorted(maps.Keys(dict)) {
		indexed = append(indexed, bucket.Doc{ID: k, Tokens: tokensOf(dict[k])})
	}

	capped := map[docid.Key][]key5.Token{}
	for _, d := range bucket.CapGroupWords(indexed, cap) {
		capped[d.ID] = d.Tokens
	}

	ref := &reference{}

	for id, d := range live {
		tokens := capped[id]
		if pending[id] {
			tokens = tokensOf(d)
		}

		ref.ids = append(ref.ids, id)
		ref.tokens = append(ref.tokens, tokens)
	}

	for _, d := range indexed {
		ref.dict = append(ref.dict, d.Tokens)
	}

	return ref
}

func (r *reference) top(q Parsed, offset, limit int, fuzzy bool) []Hit {
	enabled, df := dictMatch(q.Terms, r.dict, fuzzy)
	cands := newCandidates(len(q.Terms), 0)
	var scratch [key5.MaxUnits]uint8

	for i, tokens := range r.tokens {
		if matches, any := matchTokens(q.Terms, enabled, tokens, scratch[:]); any {
			cands.put(r.ids[i], matches)
		}
	}

	// Sort everything: the reference does not use the top-n selection.
	results := rankAll(q.Terms, cands, idfs(df, len(r.dict)), 1<<30)
	hits := []Hit{}

	for _, res := range results[min(offset, len(results)):min(offset+limit, len(results))] {
		hits = append(hits, Hit{OriginID: res.id.Origin(), ID: res.id.ID(), Coverage: res.score.coverage, Score: res.score.score})
	}

	return hits
}

// TestStaleBucket: a bucket of another version than p.log is detected, and
// the search starts over instead of mixing them.
func TestStaleBucket(t *testing.T) {
	ctx := context.Background()
	f := newFixtureOpts(t, normalize.Default, smallDocs, listsInDB())
	slot := key5.FromToken("polo").Key.Slot()

	old, _, err := f.store.Get(ctx, f.col.Idx(slot))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := f.w.Put(ctx, []collection.Doc{{ID: 8, Text: "Polo verde"}}); err != nil {
		t.Fatal(err)
	}

	if _, err := f.w.Compact(ctx); err != nil {
		t.Fatal(err)
	}

	current, _, err := f.store.Get(ctx, f.col.Idx(slot))
	if err != nil {
		t.Fatal(err)
	}

	// Put the old po.idx back: the base says the last compaction rewrote it.
	if _, err := f.store.Put(ctx, f.col.Idx(slot), old, blob.PutCond{}); err != nil {
		t.Fatal(err)
	}

	e := f.engine(DefaultOptions())

	done := make(chan Response)
	go func() {
		resp, _ := e.Search(ctx, Request{Query: "polo verde", Limit: 10})
		done <- resp
	}()

	time.Sleep(20 * time.Millisecond)

	if _, err := f.store.Put(ctx, f.col.Idx(slot), current, blob.PutCond{}); err != nil {
		t.Fatal(err)
	}

	resp := <-done
	if resp.Stats.Retries == 0 || len(resp.Hits) == 0 || resp.Hits[0].ID != 8 {
		t.Errorf("stale po.idx: %d retries, hits %v", resp.Stats.Retries, resp.Hits)
	}

	// A .db of another version than its .idx: the ETag tells.
	dbSlot := key5.FromToken("spiderman").Key.Slot()

	db, _, err := f.store.Get(ctx, f.col.DB(dbSlot))
	if err != nil {
		t.Fatal(err)
	}

	e2 := f.engine(DefaultOptions())
	search(t, e2, "spiderman", false)

	if _, err := f.store.Put(ctx, f.col.DB(dbSlot), append(slices.Clone(db), 0), blob.PutCond{}); err != nil {
		t.Fatal(err)
	}

	go func() {
		resp, _ := e2.Search(ctx, Request{Query: "spiderman", Limit: 10})
		done <- resp
	}()

	time.Sleep(20 * time.Millisecond)

	if _, err := f.store.Put(ctx, f.col.DB(dbSlot), db, blob.PutCond{}); err != nil {
		t.Fatal(err)
	}

	if resp := <-done; resp.Stats.Retries == 0 || len(resp.Hits) != 2 {
		t.Errorf("sp.db of another version: %d retries, hits %v", resp.Stats.Retries, resp.Hits)
	}
}

// TestRegroupEngine: an engine follows the grouping of the index, whatever
// its own, also when a compaction regroups it under its feet.
func TestRegroupEngine(t *testing.T) {
	ctx := context.Background()
	f := newFixtureGrouped(t, normalize.Default, smallDocs, testOptions(), layout.GroupingES100)

	queries := []string{"polo rojo", "spiderman", "agua 500", "choco", "piña"}

	want := map[string][]uint32{}
	for _, q := range queries {
		want[q] = ids(search(t, f.engine(DefaultOptions()), q, false).Hits)
	}

	plain := f.col.With(layout.GroupingNone)
	e := New(f.store, plain, f.norm, DefaultOptions())

	check := func(step string, retried bool) {
		t.Helper()

		for i, q := range queries {
			resp := search(t, e, q, false)
			if !slices.Equal(ids(resp.Hits), want[q]) {
				t.Errorf("%s: %q: %v, want %v", step, q, ids(resp.Hits), want[q])
			}

			if i == 0 && retried != (resp.Stats.Retries > 0) {
				t.Errorf("%s: %q: %d retries", step, q, resp.Stats.Retries)
			}

			if i > 0 && resp.Stats.Retries > 0 {
				t.Errorf("%s: %q: %d retries after the engine followed", step, q, resp.Stats.Retries)
			}
		}
	}

	check("index es100, engine none", true)

	// Writers go back to one bucket per slot.
	if res, err := collection.New(f.store, plain, f.norm, testOptions()).Compact(ctx); err != nil || !res.Full {
		t.Fatalf("regroup: %+v %v", res, err)
	}

	check("index regrouped to none", true)
	check("warm", false)
}

// TestTextGroups: a group adds to the score of a search that names it, below
// the text: the signature finds every member, the group
// words the first ones of each group, and neither costs a request.
func TestTextGroups(t *testing.T) {
	docs := []collection.Doc{
		{ID: 1, Text: "Juan Carlos", Group: "centro civico"},
		{ID: 2, Text: "Centro Civico"},
		{ID: 3, Text: "Juan Carlos", Group: "los condes"},
		{ID: 4, Text: "Juan", Group: "centro civico norte"},
		{ID: 5, Text: "Pedro Ignacio", Group: "centro civico"},
	}

	for i := range 95 {
		docs = append(docs, collection.Doc{ID: uint32(100 + i), Text: fmt.Sprintf("Relleno %d", i)})
	}

	opts := testOptions()
	opts.Params.GroupWordDocs = 1
	f := newFixtureOpts(t, normalize.Default, docs, opts)
	e := f.engine(DefaultOptions())

	score := func(resp Response, id uint32) int {
		for _, h := range resp.Hits {
			if h.ID == id {
				return int(h.Score)
			}
		}

		t.Fatalf("%d not in %v", id, resp.Hits)

		return 0
	}

	// The worked ranking example, plus the rarity of each word.
	resp := search(t, e, "juan carlos centro civico", false)
	if got := ids(resp.Hits); !slices.Equal(got, []uint32{1, 2, 3, 4, 5}) {
		t.Fatalf("order %v", resp.Hits)
	}

	idf := func(df int) int { return int(idfBonus(df, len(docs))) }
	// Position: 2 for the document's first word, 1 for its second, and 2
	// more for juan, the first word typed.
	want := map[uint32]int{
		1: 21 + 27 + 10 + 6 + 5 + idf(3) + idf(2),
		2: 27 + 27 + 6 + 3 + idf(1) + idf(1),
		3: 21 + 27 + 6 + 5 + idf(3) + idf(2),
		4: 21 + 8 + 4 + idf(3),
		5: 10,
	}

	for id, w := range want {
		if got := score(resp, id); got != w {
			t.Errorf("%d scores %d, want %d", id, got, w)
		}
	}

	if resp.Hits[0].Coverage != 4 || resp.Hits[4].Coverage != 2 {
		t.Errorf("coverage %v", resp.Hits)
	}

	// The signatures live in the buckets of the words: one round, p.log and
	// ju, ca, ce and ci.
	cold := f.engine(DefaultOptions())
	if resp := search(t, cold, "juan carlos centro civico", false); resp.Stats.Requests != 5 || resp.Stats.Rounds != 1 {
		t.Errorf("cold: %d requests in %d rounds", resp.Stats.Requests, resp.Stats.Rounds)
	}

	// The group alone: the text first, then every member, the whole
	// signature before the one that only starts with it.
	if got := ids(search(t, e, "centro civico", false).Hits); !slices.Equal(got, []uint32{2, 1, 5, 4}) {
		t.Errorf("centro civico: %v", got)
	}

	// One word of the group: only the group words find it, and with
	// GroupWordDocs 1 only the first member of each group has them. juan,
	// typed first, and its group word tie the text "Centro Civico".
	resp = search(t, e, "juan civico", false)
	if got := ids(resp.Hits); !slices.Equal(got, []uint32{1, 2, 4, 3}) {
		t.Errorf("juan civico: %v", resp.Hits)
	}

	if d := score(resp, 1) - score(resp, 3); d != GroupWord {
		t.Errorf("a group word adds %d", d)
	}

	// The open word: a prefix of the group words, and a signature once its
	// segment is complete.
	if got := ids(search(t, e, "juan carlos centro civ", false).Hits); !slices.Equal(got[:3], []uint32{1, 3, 2}) {
		t.Errorf("juan carlos centro civ: %v", got)
	}

	// A one-word group (los is a stopword): its signature is one segment.
	resp = search(t, e, "juan carlos condes", false)
	if got := ids(resp.Hits); got[0] != 3 || score(resp, 3)-score(resp, 1) != GroupSegment+GroupFull {
		t.Errorf("juan carlos condes: %v", resp.Hits)
	}
}
