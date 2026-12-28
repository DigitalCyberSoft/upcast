package store

import (
	"encoding/json"
	"testing"
)

// TestCompiledQueryEquivalence: compileQuery(q).match(doc) must return exactly
// what docMatches(doc, q) returns for every shape - the $in fast path and the
// fall-back path alike - so the O(n) optimization never changes results.
func TestCompiledQueryEquivalence(t *testing.T) {
	cases := []struct {
		name string
		q    Query
		doc  Doc
	}{
		{"in-int-hit", Query{"_id": Doc{"$in": []interface{}{int64(1), int64(2), int64(3)}}}, Doc{"_id": float64(2)}},
		{"in-int-miss", Query{"_id": Doc{"$in": []interface{}{int64(1), int64(2)}}}, Doc{"_id": float64(9)}},
		{"in-json-number", Query{"_id": Doc{"$in": []interface{}{int64(5)}}}, Doc{"_id": json.Number("5")}},
		{"in-string-hit", Query{"k": Doc{"$in": []interface{}{"a", "b"}}}, Doc{"k": "b"}},
		{"in-string-miss", Query{"k": Doc{"$in": []interface{}{"a", "b"}}}, Doc{"k": "z"}},
		{"in-missing-field", Query{"k": Doc{"$in": []interface{}{"a"}}}, Doc{"other": "a"}},
		{"nin-falls-back", Query{"k": Doc{"$nin": []interface{}{"a"}}}, Doc{"k": "b"}},
		{"mixed-in-and-gte-falls-back", Query{"n": Doc{"$in": []interface{}{int64(1), int64(2)}, "$gte": int64(1)}}, Doc{"n": float64(2)}},
		{"plain-equality-hit", Query{"k": "v"}, Doc{"k": "v"}},
		{"plain-equality-miss", Query{"k": "v"}, Doc{"k": "w"}},
		{"multi-field-hit", Query{"a": "x", "b": Doc{"$in": []interface{}{int64(7)}}}, Doc{"a": "x", "b": float64(7)}},
		{"multi-field-miss", Query{"a": "x", "b": Doc{"$in": []interface{}{int64(7)}}}, Doc{"a": "y", "b": float64(7)}},
		{"empty-query", Query{}, Doc{"k": "v"}},
	}
	for _, c := range cases {
		want := docMatches(c.doc, c.q)
		got := compileQuery(c.q).match(c.doc)
		if got != want {
			t.Errorf("%s: compiled=%v docMatches=%v (q=%v doc=%v)", c.name, got, want, c.q, c.doc)
		}
	}
}

// TestRemoveAllLargeInSet: a RemoveAll with a big $in id list removes exactly the
// matching docs and leaves the rest - the ClearChanges shape, now O(n).
func TestRemoveAllLargeInSet(t *testing.T) {
	db := testDB(t)
	c := db.Collection("changes")
	const total = 500
	for i := 0; i < total; i++ {
		// Insert assigns its own _id, so key off a field we control ("v").
		if _, err := c.Insert(Doc{"v": i}); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	// Remove the even "v" values via a single big $in.
	ids := make([]interface{}, 0, total/2)
	for i := 0; i < total; i += 2 {
		ids = append(ids, int64(i))
	}
	n, err := c.RemoveAll(Query{"v": Doc{"$in": ids}})
	if err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	if n != total/2 {
		t.Fatalf("removed %d, want %d", n, total/2)
	}
	remaining, err := c.Find(Query{})
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if len(remaining) != total/2 {
		t.Fatalf("remaining %d, want %d", len(remaining), total/2)
	}
	for _, d := range remaining {
		v, _ := toFloat(d["v"])
		if int(v)%2 == 0 {
			t.Fatalf("even v %v survived RemoveAll", d["v"])
		}
	}
}

// TestCountAllAndClear: the journal-cap primitives count keys and empty a
// collection without per-doc decode.
func TestCountAllAndClear(t *testing.T) {
	c := testDB(t).Collection("x")
	for i := 0; i < 100; i++ {
		if _, err := c.Insert(Doc{"v": i}); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	if n, err := c.CountAll(); err != nil || n != 100 {
		t.Fatalf("CountAll = %d, %v; want 100", n, err)
	}
	if removed, err := c.Clear(); err != nil || removed != 100 {
		t.Fatalf("Clear = %d, %v; want 100", removed, err)
	}
	if n, _ := c.CountAll(); n != 0 {
		t.Fatalf("after Clear CountAll = %d, want 0", n)
	}
}
