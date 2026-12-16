// Package jsonx checks that a request body is JSON every parser reads the same way.
//
// The gateway inspects a request with Go's parser and the provider reads it
// with its own. Where parsers disagree, an attacker can show the gateway one
// request and the provider another: duplicate keys (some parsers keep the
// first value, some the last), data after the first value, or nesting deep
// enough that one parser gives up. Strict rejects all three.
package jsonx

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// MaxDepth bounds nesting; real API requests are a few levels deep.
const MaxDepth = 64

var (
	ErrTrailing = errors.New("unexpected data after the JSON value")
	ErrTooDeep  = fmt.Errorf("JSON nested deeper than %d levels", MaxDepth)
)

// Strict returns nil if b is exactly one JSON value with no duplicate object
// keys (compared exactly, as providers do) and no deeper than MaxDepth.
func Strict(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := walk(dec, 0); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return ErrTrailing
	}
	return nil
}

func walk(dec *json.Decoder, depth int) error {
	t, err := dec.Token()
	if err != nil {
		return err
	}
	d, ok := t.(json.Delim)
	if !ok {
		return nil // a scalar
	}
	if depth >= MaxDepth {
		return ErrTooDeep
	}
	switch d {
	case '{':
		seen := map[string]struct{}{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return err
			}
			k, ok := kt.(string)
			if !ok {
				return fmt.Errorf("object key is not a string")
			}
			if _, dup := seen[k]; dup {
				return fmt.Errorf("duplicate key %q", k)
			}
			seen[k] = struct{}{}
			if err := walk(dec, depth+1); err != nil {
				return err
			}
		}
	case '[':
		for dec.More() {
			if err := walk(dec, depth+1); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unexpected %q", d)
	}
	_, err = dec.Token() // the closing delimiter
	return err
}

// LooksLikeJSON reports whether a body should be treated as JSON: its
// Content-Type says so, or (with no usable Content-Type) it starts like an
// object or array.
func LooksLikeJSON(contentType string, b []byte) bool {
	ct := contentType
	if i := bytes.IndexByte([]byte(ct), ';'); i >= 0 {
		ct = ct[:i]
	}
	switch {
	case ct == "application/json" || (len(ct) > 5 && ct[len(ct)-5:] == "+json"):
		return true
	case ct == "" || ct == "text/plain" || ct == "application/x-www-form-urlencoded":
		// curl -d sends form-urlencoded by default; many clients send no type.
		t := bytes.TrimLeft(b, " \t\r\n")
		return len(t) > 0 && (t[0] == '{' || t[0] == '[')
	}
	return false
}
