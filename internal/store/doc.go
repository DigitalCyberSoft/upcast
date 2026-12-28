// Package store keeps what the server has to remember: settings, progress,
// playlists, the library, paired devices. They are JSON documents in
// collections, backed by a single bbolt database file (one bucket per
// collection) with one mutex for all of them, so a slow operation on one
// collection holds up the others.
package store

import (
	"bytes"
	"encoding/json"
	"math"
	"reflect"
)

// Doc is a JSON document as stored in a collection. Numbers are kept as
// json.Number so integer fields (e.g. _id, lastWatched) survive round trips
// exactly; helper accessors convert to Go types.
type Doc map[string]interface{}

// toDoc converts a struct (or map) into a Doc, normalizing numbers.
func toDoc(v interface{}) (Doc, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return fromJSON(b)
}

// fromJSON decodes JSON bytes into a Doc preserving number precision.
func fromJSON(b []byte) (Doc, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var m map[string]interface{}
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

// fromDoc decodes a Doc into a typed struct.
func fromDoc(d Doc, v interface{}) error {
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// --- field accessors --------------------------------------------------------

// GetString returns the string value of key, or "".
func (d Doc) GetString(key string) string {
	s, _ := d[key].(string)
	return s
}

// GetInt64 returns the integer value of key (from json.Number, ints or
// floats), or 0.
func (d Doc) GetInt64(key string) int64 {
	n, _ := toFloat(d[key])
	return int64(n)
}

// GetFloat returns the float value of key, or 0.
func (d Doc) GetFloat(key string) float64 {
	n, _ := toFloat(d[key])
	return n
}

// GetBool returns the boolean value of key, or false.
func (d Doc) GetBool(key string) bool {
	b, _ := d[key].(bool)
	return b
}

// GetID returns the document's _id (int64), or 0.
func (d Doc) GetID() int64 {
	return d.GetInt64("_id")
}

// toFloat converts a stored JSON value (json.Number, int*, float*, or the
// original Go number types) to float64.
func toFloat(v interface{}) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint64:
		return float64(n), true
	case uint32:
		return float64(n), true
	}
	return 0, false
}

// normValue converts any stored/query value into a comparable form.
func normValue(v interface{}) interface{} {
	switch n := v.(type) {
	case json.Number:
		if f, err := n.Float64(); err == nil {
			return f
		}
		return v
	case int:
		return float64(n)
	case int32:
		return float64(n)
	case int64:
		return float64(n)
	case uint:
		return float64(n)
	case uint32:
		return float64(n)
	case uint64:
		return float64(n)
	case float32:
		return float64(n)
	case []interface{}:
		out := make([]interface{}, len(n))
		for i, e := range n {
			out[i] = normValue(e)
		}
		return out
	case map[string]interface{}:
		out := make(map[string]interface{}, len(n))
		for k, e := range n {
			out[k] = normValue(e)
		}
		return out
	}
	return v
}

// valuesEqual compares two stored/query values, treating numeric types as
// equal when their float64 values are equal.
func valuesEqual(a, b interface{}) bool {
	a, b = normValue(a), normValue(b)
	af, aok := a.(float64)
	bf, bok := b.(float64)
	if aok && bok {
		return af == bf
	}
	return reflect.DeepEqual(a, b)
}

// compareValues orders values for sorting: nil < bool < number < string <
// complex (compared by JSON representation). Returns -1, 0, 1.
func compareValues(a, b interface{}) int {
	a, b = normValue(a), normValue(b)
	rank := func(v interface{}) int {
		switch v.(type) {
		case nil:
			return 0
		case bool:
			return 1
		case float64:
			return 2
		case string:
			return 3
		}
		return 4
	}
	ra, rb := rank(a), rank(b)
	if ra != rb {
		if ra < rb {
			return -1
		}
		return 1
	}
	switch a := a.(type) {
	case nil:
		return 0
	case bool:
		b := b.(bool)
		if a == b {
			return 0
		}
		if !a {
			return -1
		}
		return 1
	case float64:
		b := b.(float64)
		switch {
		case a < b:
			return -1
		case a > b:
			return 1
		}
		return 0
	case string:
		b := b.(string)
		switch {
		case a < b:
			return -1
		case a > b:
			return 1
		}
		return 0
	}
	// Complex values: compare by JSON bytes.
	aj, _ := json.Marshal(a)
	bj, _ := json.Marshal(b)
	return bytes.Compare(aj, bj)
}

// isZero reports whether v is a zero value (used for fixture comparison).
func isZero(v interface{}) bool {
	switch n := v.(type) {
	case nil:
		return true
	case string:
		return n == ""
	case bool:
		return !n
	case float64:
		return n == 0 || math.IsNaN(n)
	case json.Number:
		f, err := n.Float64()
		return err == nil && f == 0
	case []interface{}:
		return len(n) == 0
	}
	return false
}
