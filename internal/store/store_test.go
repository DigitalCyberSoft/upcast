package store

import (
	"testing"
)

func testDB(t *testing.T) *DB {
	t.Helper()
	db, err := OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestCollectionCRUD(t *testing.T) {
	c := testDB(t).Collection("t1")

	doc, err := c.Insert(Doc{"name": "a", "n": float64(1)})
	if err != nil {
		t.Fatal(err)
	}
	if doc.GetID() != 1 {
		t.Fatalf("first id = %d, want 1", doc.GetID())
	}
	doc2, err := c.Insert(Doc{"name": "b", "n": float64(2)})
	if err != nil {
		t.Fatal(err)
	}
	if doc2.GetID() != 2 {
		t.Fatalf("second id = %d, want 2", doc2.GetID())
	}

	got, err := c.FindOne(Query{"name": "a"})
	if err != nil || got == nil {
		t.Fatalf("findOne: %v %v", got, err)
	}
	if got.GetString("name") != "a" || got.GetFloat("n") != 1 {
		t.Fatalf("doc mismatch: %v", got)
	}

	// ids persist across restarts (nedb auto-increment semantics)
	db2, err := OpenDB(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	_ = db2

	// update $set semantics
	n, err := c.Update(Query{"name": "a"}, Doc{"n": float64(42)})
	if err != nil || n != 1 {
		t.Fatalf("update: %d %v", n, err)
	}
	got, _ = c.FindOne(Query{"name": "a"})
	if got.GetFloat("n") != 42 {
		t.Fatalf("update failed: %v", got)
	}

	// update only the first match (nedb default)
	_, _ = c.Insert(Doc{"name": "a", "n": float64(99)})
	n, _ = c.Update(Query{"name": "a"}, Doc{"n": float64(1)})
	if n != 1 {
		t.Fatalf("update matched %d, want 1", n)
	}
	count, _ := c.Count(Query{"name": "a", "n": float64(1)})
	if count != 1 {
		t.Fatalf("update should touch one doc, count=%d", count)
	}

	// remove single (nedb default)
	n, err = c.Remove(Query{"name": "b"})
	if err != nil || n != 1 {
		t.Fatalf("remove: %d %v", n, err)
	}
	got, _ = c.FindOne(Query{"name": "b"})
	if got != nil {
		t.Fatalf("b still present")
	}

	// removeAll multi
	n, _ = c.RemoveAll(Query{"name": "a"})
	if n != 2 {
		t.Fatalf("removeAll removed %d, want 2", n)
	}
}

func TestQueryOperators(t *testing.T) {
	c := testDB(t).Collection("t2")
	for i := 1; i <= 5; i++ {
		_, err := c.Insert(Doc{"n": float64(i), "tag": string([]byte{byte('a' + i - 1)})})
		if err != nil {
			t.Fatal(err)
		}
	}
	// $in
	docs, err := c.Find(Query{"n": Doc{"$in": []interface{}{float64(1), float64(3)}}})
	if err != nil || len(docs) != 2 {
		t.Fatalf("$in: %d %v", len(docs), err)
	}
	// $gte/$lte
	docs, _ = c.Find(Query{"n": Doc{"$gte": float64(3), "$lte": float64(4)}})
	if len(docs) != 2 {
		t.Fatalf("$gte/$lte: %d", len(docs))
	}
	// $ne
	docs, _ = c.Find(Query{"n": Doc{"$ne": float64(5)}})
	if len(docs) != 4 {
		t.Fatalf("$ne: %d", len(docs))
	}
	// $regex (unanchored contains, like JS RegExp.test)
	docs, _ = c.Find(Query{"tag": Doc{"$regex": "d", "$options": "i"}})
	if len(docs) != 1 || docs[0].GetFloat("n") != 4 {
		t.Fatalf("$regex: %d", len(docs))
	}
	// $nin
	docs, _ = c.Find(Query{"n": Doc{"$nin": []interface{}{float64(1), float64(2), float64(3)}}})
	if len(docs) != 2 {
		t.Fatalf("$nin: %d", len(docs))
	}
}

func TestSortAndLimit(t *testing.T) {
	c := testDB(t).Collection("t3")
	for _, v := range []float64{3, 1, 4, 1, 5} {
		if _, err := c.Insert(Doc{"n": v}); err != nil {
			t.Fatal(err)
		}
	}
	docs, err := c.FindSorted(Query{}, []SortField{{Field: "n", Desc: true}}, 3)
	if err != nil {
		t.Fatal(err)
	}
	want := []float64{5, 4, 3}
	for i, d := range docs {
		if d.GetFloat("n") != want[i] {
			t.Fatalf("sort[%d] = %v, want %v", i, d.GetFloat("n"), want[i])
		}
	}
	// stable order for equal keys: insertion order
	docs, _ = c.FindSorted(Query{}, []SortField{{Field: "n", Desc: false}}, 0)
	if docs[0].GetID() != 2 || docs[1].GetID() != 4 { // both n=1, insertion order
		t.Fatalf("stable sort broken: %v %v", docs[0].GetID(), docs[1].GetID())
	}
}

func TestUpsertAndInc(t *testing.T) {
	c := testDB(t).Collection("t4")
	// upsert inserts
	got, err := c.Upsert(Query{"k": "x"}, Doc{"k": "x", "v": float64(1)})
	if err != nil || got.GetID() != 1 {
		t.Fatalf("upsert insert: %v %v", got, err)
	}
	// upsert updates
	got, err = c.Upsert(Query{"k": "x"}, Doc{"k": "x", "v": float64(2)})
	if err != nil || got.GetID() != 1 || got.GetFloat("v") != 2 {
		t.Fatalf("upsert update: %v %v", got, err)
	}
	// $inc
	n, err := c.Inc(Query{"k": "x"}, "v", 5)
	if err != nil || n != 1 {
		t.Fatalf("inc: %d %v", n, err)
	}
	got, _ = c.FindOne(Query{"k": "x"})
	if got.GetFloat("v") != 7 {
		t.Fatalf("inc value = %v, want 7", got.GetFloat("v"))
	}
	// IncAll
	_, _ = c.Insert(Doc{"k": "x", "v": float64(10)})
	n, err = c.IncAll(Query{"k": "x"}, "v", 1)
	if err != nil || n != 2 {
		t.Fatalf("incall: %d %v", n, err)
	}
}

func TestCollectionPersistence(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := db.Collection("persist")
	for i := 1; i <= 3; i++ {
		if _, err := c.Insert(Doc{"i": float64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// reopen: docs and the id sequence survive
	db2, err := OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	c2 := db2.Collection("persist")
	if n, _ := c2.Count(Query{}); n != 3 {
		t.Fatalf("persisted count = %d, want 3", n)
	}
	doc, err := c2.Insert(Doc{"i": float64(9)})
	if err != nil {
		t.Fatal(err)
	}
	if doc.GetID() != 4 {
		t.Fatalf("id sequence not persisted: %d, want 4", doc.GetID())
	}
}
