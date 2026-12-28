package store

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"sync"

	bbolt "go.etcd.io/bbolt"
)

// DB is the bbolt-backed document store. All collections live in one bolt
// database file; each collection is one bucket. nedb semantics: documents are
// JSON objects with an auto-incrementing integer _id per collection.
type DB struct {
	mu   sync.Mutex
	path string
	b    *bbolt.DB
}

// openDB opens (creating if necessary) the bbolt database inside dataDir.
func openDB(dataDir string) (*DB, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, "upcast.db")
	b, err := bbolt.Open(path, 0o600, nil)
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	return &DB{path: path, b: b}, nil
}

// Close flushes and closes the underlying database.
func (db *DB) Close() error {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.b.Close()
}

// Path returns the database file path.
func (db *DB) Path() string { return db.path }

// Collection returns the named collection (bucket), creating it if needed.
func (db *DB) Collection(name string) *Collection {
	return &Collection{db: db, name: name}
}

// Collection is a set of JSON documents keyed by _id, with nedb-style query
// support. All operations are serialized by the DB mutex; bolt transactions
// are short and synchronous, mirroring nedb's synchronous callback semantics.
type Collection struct {
	db   *DB
	name string
}

// Name returns the collection name.
func (c *Collection) Name() string { return c.name }

// SortField describes one sort key (like nedb's .sort({field: -1})).
type SortField struct {
	Field string
	Desc  bool
}

// Query is a nedb-style match expression: {field: value} for equality, or
// {field: {op: value, ...}} for operators. Supported operators: $in, $nin,
// $gte, $gt, $lte, $lt, $ne, $regex (with $options for "i").
type Query map[string]interface{}

// Insert adds a document, assigning a fresh auto-incrementing _id, and
// returns the stored document.
func (c *Collection) Insert(doc Doc) (Doc, error) {
	if doc == nil {
		doc = Doc{}
	}
	c.db.mu.Lock()
	defer c.db.mu.Unlock()

	var out Doc
	err := c.db.b.Update(func(tx *bbolt.Tx) error {
		b, err := c.bucket(tx)
		if err != nil {
			return err
		}
		id, err := c.nextID(tx)
		if err != nil {
			return err
		}
		d := make(Doc, len(doc)+1)
		for k, v := range doc {
			d[k] = v
		}
		d["_id"] = id
		bytes, err := json.Marshal(d)
		if err != nil {
			return err
		}
		if err := b.Put([]byte(idKey(id)), bytes); err != nil {
			return err
		}
		out, err = fromJSON(bytes)
		return err
	})
	return out, err
}

// InsertAll inserts multiple documents.
func (c *Collection) InsertAll(docs []Doc) ([]Doc, error) {
	out := make([]Doc, 0, len(docs))
	for _, d := range docs {
		inserted, err := c.Insert(d)
		if err != nil {
			return nil, err
		}
		out = append(out, inserted)
	}
	return out, nil
}

// FindOne returns the first matching document, or nil.
func (c *Collection) FindOne(q Query) (Doc, error) {
	docs, err := c.FindSorted(q, nil, 1)
	if err != nil {
		return nil, err
	}
	if len(docs) == 0 {
		return nil, nil
	}
	return docs[0], nil
}

// Find returns all matching documents in insertion order.
func (c *Collection) Find(q Query) ([]Doc, error) {
	return c.FindSorted(q, nil, 0)
}

// FindSorted returns matching documents sorted by the given keys, limited to
// limit (0 = no limit).
func (c *Collection) FindSorted(q Query, sortBy []SortField, limit int) ([]Doc, error) {
	c.db.mu.Lock()
	defer c.db.mu.Unlock()

	cq := compileQuery(q)
	var out []Doc
	err := c.db.b.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(c.name))
		if b == nil {
			return nil
		}
		var matches []Doc
		err := b.ForEach(func(k, v []byte) error {
			doc, err := fromJSON(v)
			if err != nil {
				return err
			}
			if cq.match(doc) {
				matches = append(matches, doc)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if len(sortBy) > 0 {
			sort.SliceStable(matches, func(i, j int) bool {
				for _, sf := range sortBy {
					cmp := compareValues(matches[i][sf.Field], matches[j][sf.Field])
					if cmp == 0 {
						continue
					}
					if sf.Desc {
						return cmp > 0
					}
					return cmp < 0
				}
				return false
			})
		}
		if limit > 0 && len(matches) > limit {
			matches = matches[:limit]
		}
		out = matches
		return nil
	})
	return out, err
}

// Update applies partial (nedb $set semantics) to the FIRST matching
// document and returns the number of documents updated (0 or 1).
func (c *Collection) Update(q Query, partial Doc) (int, error) {
	return c.update(q, partial, false, 0)
}

// UpdateAll applies partial to ALL matching documents.
func (c *Collection) UpdateAll(q Query, partial Doc) (int, error) {
	return c.update(q, partial, true, 0)
}

// Upsert updates the first matching document, or inserts doc if nothing
// matches (nedb {upsert: true} semantics).
func (c *Collection) Upsert(q Query, doc Doc) (Doc, error) {
	n, err := c.update(q, doc, false, 0)
	if err != nil {
		return nil, err
	}
	if n > 0 {
		return c.FindOne(q)
	}
	return c.Insert(doc)
}

// Inc atomically adds delta to the numeric field of the first matching doc
// (nedb $inc), returning the number of docs updated.
func (c *Collection) Inc(q Query, field string, delta float64) (int, error) {
	return c.inc(q, field, delta, false)
}

// IncAll adds delta to the numeric field of every matching doc.
func (c *Collection) IncAll(q Query, field string, delta float64) (int, error) {
	return c.inc(q, field, delta, true)
}

func (c *Collection) update(q Query, partial Doc, multi bool, _ int) (int, error) {
	c.db.mu.Lock()
	defer c.db.mu.Unlock()

	cq := compileQuery(q)
	count := 0
	err := c.db.b.Update(func(tx *bbolt.Tx) error {
		b, err := c.bucket(tx)
		if err != nil {
			return err
		}
		forErr := b.ForEach(func(k, v []byte) error {
			doc, err := fromJSON(v)
			if err != nil {
				return err
			}
			if !cq.match(doc) {
				return nil
			}
			// $set semantics: merge partial into the doc, preserving _id.
			merged := make(Doc, len(doc)+len(partial))
			for kk, vv := range doc {
				merged[kk] = vv
			}
			for kk, vv := range partial {
				if kk == "_id" {
					continue // _id is immutable
				}
				merged[kk] = vv
			}
			bytes, err := json.Marshal(merged)
			if err != nil {
				return err
			}
			if err := b.Put(k, bytes); err != nil {
				return err
			}
			count++
			if !multi {
				return errStopScan
			}
			return nil
		})
		if forErr == errStopScan {
			return nil // commit; errStopScan is only an early-exit signal
		}
		return forErr
	})
	return count, err
}

func (c *Collection) inc(q Query, field string, delta float64, multi bool) (int, error) {
	c.db.mu.Lock()
	defer c.db.mu.Unlock()

	cq := compileQuery(q)
	count := 0
	err := c.db.b.Update(func(tx *bbolt.Tx) error {
		b, err := c.bucket(tx)
		if err != nil {
			return err
		}
		forErr := b.ForEach(func(k, v []byte) error {
			doc, err := fromJSON(v)
			if err != nil {
				return err
			}
			if !cq.match(doc) {
				return nil
			}
			cur, _ := toFloat(doc[field])
			doc[field] = json.Number(strconv.FormatFloat(cur+delta, 'g', -1, 64))
			bytes, err := json.Marshal(doc)
			if err != nil {
				return err
			}
			if err := b.Put(k, bytes); err != nil {
				return err
			}
			count++
			if !multi {
				return errStopScan
			}
			return nil
		})
		if forErr == errStopScan {
			return nil
		}
		return forErr
	})
	return count, err
}

// Remove deletes the FIRST matching document (nedb default), returning how
// many were removed (0 or 1).
func (c *Collection) Remove(q Query) (int, error) {
	return c.remove(q, false)
}

// RemoveAll deletes every matching document (nedb {multi: true}).
func (c *Collection) RemoveAll(q Query) (int, error) {
	return c.remove(q, true)
}

func (c *Collection) remove(q Query, multi bool) (int, error) {
	c.db.mu.Lock()
	defer c.db.mu.Unlock()

	cq := compileQuery(q)
	count := 0
	err := c.db.b.Update(func(tx *bbolt.Tx) error {
		b, err := c.bucket(tx)
		if err != nil {
			return err
		}
		// Collect matching keys, then delete AFTER the scan: deleting during
		// ForEach advances the cursor past the following key, so an in-loop
		// Delete silently skips docs (RemoveAll left some behind, which let the
		// device-change backlog grow). ForEach keys are only valid during
		// iteration, so copy each one.
		var keys [][]byte
		forErr := b.ForEach(func(k, v []byte) error {
			doc, err := fromJSON(v)
			if err != nil {
				return err
			}
			if !cq.match(doc) {
				return nil
			}
			keys = append(keys, append([]byte(nil), k...))
			if !multi {
				return errStopScan
			}
			return nil
		})
		if forErr != nil && forErr != errStopScan {
			return forErr
		}
		for _, k := range keys {
			if err := b.Delete(k); err != nil {
				return err
			}
			count++
		}
		if forErr == errStopScan {
			return nil
		}
		return forErr
	})
	return count, err
}

// Count returns the number of matching documents.
func (c *Collection) Count(q Query) (int, error) {
	docs, err := c.Find(q)
	return len(docs), err
}

// CountAll returns the total number of documents.
// CountAll returns the total document count, counting keys WITHOUT decoding each
// (unlike Count(q), which must unmarshal to match a query). A key-only scan stays
// cheap on a large collection - used to cap the change journal.
func (c *Collection) CountAll() (int, error) {
	c.db.mu.Lock()
	defer c.db.mu.Unlock()
	n := 0
	err := c.db.b.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(c.name))
		if b == nil {
			return nil
		}
		return b.ForEach(func(_, _ []byte) error { n++; return nil })
	})
	return n, err
}

// Clear removes every document, deleting keys directly with no per-doc decode -
// the fast path for emptying a large collection (e.g. a blown change journal).
func (c *Collection) Clear() (int, error) {
	c.db.mu.Lock()
	defer c.db.mu.Unlock()
	count := 0
	err := c.db.b.Update(func(tx *bbolt.Tx) error {
		b, err := c.bucket(tx)
		if err != nil {
			return err
		}
		var keys [][]byte
		if err := b.ForEach(func(k, _ []byte) error {
			keys = append(keys, append([]byte(nil), k...))
			return nil
		}); err != nil {
			return err
		}
		for _, k := range keys {
			if err := b.Delete(k); err != nil {
				return err
			}
			count++
		}
		return nil
	})
	return count, err
}

// --- internals ---------------------------------------------------------------

var errStopScan = fmt.Errorf("stop scan")

func (c *Collection) bucket(tx *bbolt.Tx) (*bbolt.Bucket, error) {
	b, err := tx.CreateBucketIfNotExists([]byte(c.name))
	if err != nil {
		return nil, fmt.Errorf("store: bucket %s: %w", c.name, err)
	}
	return b, nil
}

// nextID returns the next auto-increment id for the collection.
func (c *Collection) nextID(tx *bbolt.Tx) (int64, error) {
	meta, err := tx.CreateBucketIfNotExists([]byte(metaBucket))
	if err != nil {
		return 0, err
	}
	key := []byte("seq-" + c.name)
	var seq uint64
	if v := meta.Get(key); len(v) == 8 {
		seq = binary.BigEndian.Uint64(v)
	}
	seq++
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], seq)
	if err := meta.Put(key, buf[:]); err != nil {
		return 0, err
	}
	return int64(seq), nil
}

const metaBucket = "store-meta"

func idKey(id int64) string { return strconv.FormatInt(id, 10) }

// docMatches tests a document against a query.
// compiledQuery is a query pre-processed for fast bulk matching: a pure
// {field: {$in: [...]}} condition over scalar values is hashed into a set so
// each doc is tested in O(1) instead of O(list length). This is what keeps a
// large RemoveAll/Find - e.g. ClearChanges over a full-rescan delta of tens of
// thousands of ids - from being O(n*m) and stalling the whole store, which
// shares one mutex across every collection. Any other condition keeps exact
// condMatches semantics (it is stored raw and evaluated the slow way).
type compiledQuery []compiledField

type compiledField struct {
	field string
	inSet map[interface{}]bool // non-nil => cond is a pure {$in:[...]} of scalars
	cond  interface{}          // raw cond, used when inSet == nil
}

func compileQuery(q Query) compiledQuery {
	out := make(compiledQuery, 0, len(q))
	for field, cond := range q {
		cf := compiledField{field: field, cond: cond}
		if set, ok := pureInSet(cond); ok {
			cf.inSet = set
		}
		out = append(out, cf)
	}
	return out
}

// pureInSet returns a hashed membership set when cond is EXACTLY {$in: [...]}
// over scalar values - the only shape safe to short-circuit. ok=false for mixed
// operators or non-scalar lists, so those fall back to condMatches unchanged.
func pureInSet(cond interface{}) (map[interface{}]bool, bool) {
	ops, ok := cond.(map[string]interface{})
	if !ok {
		d, isDoc := cond.(Doc)
		if !isDoc {
			return nil, false
		}
		ops = map[string]interface{}(d)
	}
	if len(ops) != 1 {
		return nil, false
	}
	arg, ok := ops["$in"].([]interface{})
	if !ok {
		return nil, false
	}
	set := make(map[interface{}]bool, len(arg))
	for _, item := range arg {
		nv := normValue(item)
		switch nv.(type) {
		case float64, string, bool, nil:
			set[nv] = true
		default:
			return nil, false // non-scalar in the list: fall back to the linear path
		}
	}
	return set, true
}

// match tests a doc against the compiled query (same result as docMatches).
func (cq compiledQuery) match(doc Doc) bool {
	for _, cf := range cq {
		if cf.inSet != nil {
			nv := normValue(doc[cf.field])
			switch nv.(type) {
			case float64, string, bool, nil:
				if !cf.inSet[nv] {
					return false
				}
			default:
				return false // a non-scalar value cannot be in a scalar $in set
			}
			continue
		}
		if !condMatches(doc[cf.field], cf.cond) {
			return false
		}
	}
	return true
}

func docMatches(doc Doc, q Query) bool {
	for field, cond := range q {
		var dv interface{}
		if field == "_id" {
			dv = doc["_id"]
		} else {
			dv = doc[field]
		}
		if !condMatches(dv, cond) {
			return false
		}
	}
	return true
}

func condMatches(dv, cond interface{}) bool {
	if d, ok := cond.(Doc); ok {
		cond = map[string]interface{}(d)
	}
	ops, isOps := cond.(map[string]interface{})
	if !isOps {
		return valuesEqual(dv, cond)
	}
	for op, arg := range ops {
		switch op {
		case "$in":
			list, ok := arg.([]interface{})
			if !ok {
				return false
			}
			found := false
			for _, item := range list {
				if valuesEqual(dv, item) {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		case "$nin":
			list, ok := arg.([]interface{})
			if !ok {
				return false
			}
			for _, item := range list {
				if valuesEqual(dv, item) {
					return false
				}
			}
		case "$ne":
			if valuesEqual(dv, arg) {
				return false
			}
		case "$gte":
			if compareValues(dv, arg) < 0 {
				return false
			}
		case "$gt":
			if compareValues(dv, arg) <= 0 {
				return false
			}
		case "$lte":
			if compareValues(dv, arg) > 0 {
				return false
			}
		case "$lt":
			if compareValues(dv, arg) >= 0 {
				return false
			}
		case "$regex":
			pattern, ok := arg.(string)
			if !ok {
				return false
			}
			if opts, ok := ops["$options"]; ok && opts == "i" {
				pattern = "(?i)" + pattern
			}
			re, err := regexp.Compile(pattern)
			if err != nil {
				return false
			}
			s, _ := dv.(string)
			if !re.MatchString(s) {
				return false
			}
		}
	}
	return true
}
