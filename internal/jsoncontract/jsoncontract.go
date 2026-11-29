// Package jsoncontract checks command output against the mechanical rules of
// flyctl's JSON output contract (docs/json-output.md). Use it in tests for any
// command that gains --json output.
package jsoncontract

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

var snakeCase = regexp.MustCompile(`^[a-z0-9]+(_[a-z0-9]+)*$`)

type options struct {
	userKeys map[string]bool
}

// Option adjusts a Check.
type Option func(*options)

// UserKeys marks object fields whose children are user data, such as env
// vars, metadata or labels. Keys inside those objects keep the user's spelling
// and aren't checked. Name the field itself ("env"), at any depth.
func UserKeys(fields ...string) Option {
	return func(o *options) {
		for _, f := range fields {
			o.userKeys[f] = true
		}
	}
}

// Check validates data as one JSON document or as NDJSON (one document per
// line) and reports every key that isn't snake_case.
func Check(data []byte, opts ...Option) error {
	o := options{userKeys: map[string]bool{}}
	for _, opt := range opts {
		opt(&o)
	}

	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return errors.New("no JSON output")
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()

	var problems []string
	for n := 0; ; n++ {
		var v any
		err := dec.Decode(&v)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("document %d: invalid JSON: %w", n, err)
		}

		walk(v, fmt.Sprintf("doc[%d]", n), &o, &problems)
	}

	if len(problems) > 0 {
		return fmt.Errorf("keys aren't snake_case: %s", strings.Join(problems, ", "))
	}

	return nil
}

func walk(v any, path string, o *options, problems *[]string) {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			p := path + "." + k
			if !snakeCase.MatchString(k) {
				*problems = append(*problems, p)
			}
			if o.userKeys[k] {
				// The values under a user-data field may themselves be curated
				// objects, but their keys are the user's.
				continue
			}
			walk(child, p, o, problems)
		}
	case []any:
		for i, child := range t {
			walk(child, fmt.Sprintf("%s[%d]", path, i), o, problems)
		}
	}
}
