// Package schema checks a JSON document against a JSON Schema (draft 2020-12), for the tests that hold monkeydo's output
// to a contract. It reads the keywords the change_event contract uses (type, const, enum, required, properties,
// additionalProperties, items, pattern, minimum, maxLength, format date-time, allOf, if/then) and ignores the others
// ($schema, $id, $comment, title, description), so a schema that uses another keyword is refused, never half read. It is
// for tests: nothing on a node uses it.
package schema

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"time"
	"unicode/utf8"
)

// ignored are the keywords that annotate the schema and never judge a document.
var ignored = map[string]bool{"$schema": true, "$id": true, "$comment": true, "title": true, "description": true}

// Validate reports why doc does not match schema, or nil when it does.
func Validate(schema, doc []byte) error {
	var s, d any
	if err := json.Unmarshal(schema, &s); err != nil {
		return fmt.Errorf("schema: %v", err)
	}
	if err := json.Unmarshal(doc, &d); err != nil {
		return fmt.Errorf("document: %v", err)
	}
	return check(s, d, "$")
}

func check(schema, doc any, at string) error {
	s, ok := schema.(map[string]any)
	if !ok {
		return fmt.Errorf("%s: the schema is not an object", at)
	}
	keys := make([]string, 0, len(s))
	for k := range s {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := s[k]
		var err error
		switch k {
		case "type":
			err = checkType(v.(string), doc, at)
		case "const":
			if !equal(v, doc) {
				err = fmt.Errorf("%s: is %v, want %v", at, doc, v)
			}
		case "enum":
			found := false
			for _, e := range v.([]any) {
				found = found || equal(e, doc)
			}
			if !found {
				err = fmt.Errorf("%s: %v is not one of %v", at, doc, v)
			}
		case "required":
			if obj, ok := doc.(map[string]any); ok {
				for _, name := range v.([]any) {
					if _, has := obj[name.(string)]; !has {
						err = fmt.Errorf("%s: %s is required", at, name)
						break
					}
				}
			}
		case "properties":
			if obj, ok := doc.(map[string]any); ok {
				props := v.(map[string]any)
				for _, name := range sortedKeys(obj) {
					if sub, ok := props[name]; ok {
						if err = check(sub, obj[name], at+"."+name); err != nil {
							break
						}
					}
				}
			}
		case "additionalProperties":
			if obj, ok := doc.(map[string]any); ok && v == false {
				props, _ := s["properties"].(map[string]any)
				for _, name := range sortedKeys(obj) {
					if _, ok := props[name]; !ok {
						err = fmt.Errorf("%s: %s is not in the schema", at, name)
						break
					}
				}
			} else if v != false && v != true {
				err = fmt.Errorf("%s: additionalProperties other than a boolean is not read", at)
			}
		case "items":
			if arr, ok := doc.([]any); ok {
				for i, e := range arr {
					if err = check(v, e, fmt.Sprintf("%s[%d]", at, i)); err != nil {
						break
					}
				}
			}
		case "pattern":
			if str, ok := doc.(string); ok {
				if m, merr := regexp.MatchString(v.(string), str); merr != nil || !m {
					err = fmt.Errorf("%s: %q does not match %s (%v)", at, str, v, merr)
				}
			}
		case "minimum":
			if n, ok := doc.(float64); ok && n < v.(float64) {
				err = fmt.Errorf("%s: %v is under %v", at, n, v)
			}
		case "maxLength":
			if str, ok := doc.(string); ok && float64(utf8.RuneCountInString(str)) > v.(float64) {
				err = fmt.Errorf("%s: %d characters, over %v", at, utf8.RuneCountInString(str), v)
			}
		case "format":
			if str, ok := doc.(string); ok {
				if v != "date-time" {
					err = fmt.Errorf("%s: format %v is not read", at, v)
				} else if _, terr := time.Parse(time.RFC3339, str); terr != nil {
					err = fmt.Errorf("%s: %q is not an RFC 3339 date-time", at, str)
				}
			}
		case "allOf":
			for _, sub := range v.([]any) {
				if err = check(sub, doc, at); err != nil {
					break
				}
			}
		case "not":
			if check(v, doc, at) == nil {
				err = fmt.Errorf("%s: matches a schema it must not match", at)
			}
		case "if", "then":
			// handled together below
		default:
			if !ignored[k] {
				err = fmt.Errorf("%s: the keyword %q is not read", at, k)
			}
		}
		if err != nil {
			return err
		}
	}
	if cond, ok := s["if"]; ok {
		if check(cond, doc, at) == nil {
			if then, ok := s["then"]; ok {
				return check(then, doc, at)
			}
		}
	}
	return nil
}

func checkType(want string, doc any, at string) error {
	ok := false
	switch want {
	case "object":
		_, ok = doc.(map[string]any)
	case "array":
		_, ok = doc.([]any)
	case "string":
		_, ok = doc.(string)
	case "number":
		_, ok = doc.(float64)
	case "integer":
		n, isNum := doc.(float64)
		ok = isNum && n == math.Trunc(n)
	case "boolean":
		_, ok = doc.(bool)
	default:
		return fmt.Errorf("%s: the type %q is not read", at, want)
	}
	if !ok {
		return fmt.Errorf("%s: %v is not a %s", at, doc, want)
	}
	return nil
}

func equal(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
