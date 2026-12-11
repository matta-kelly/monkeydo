package schema

import "testing"

const demo = `{"type":"object","required":["a"],"additionalProperties":false,
 "properties":{"a":{"enum":["x","y"]},"b":{"type":"number","minimum":0},"c":{"type":"string","pattern":"^[0-9]+$","maxLength":3}},
 "allOf":[{"if":{"properties":{"a":{"const":"x"}}},"then":{"required":["b"]}}]}`

func TestValidate(t *testing.T) {
	for doc, ok := range map[string]bool{
		`{"a":"y"}`:            true,
		`{"a":"x","b":1}`:      true,
		`{"a":"x"}`:            false, // if a is x, b is required
		`{"b":1}`:              false, // a is required
		`{"a":"z"}`:            false,
		`{"a":"y","d":1}`:      false, // no other property
		`{"a":"y","b":-1}`:     false,
		`{"a":"y","c":"12"}`:   true,
		`{"a":"y","c":"1234"}`: false,
		`{"a":"y","c":"ab"}`:   false,
		`[]`:                   false,
	} {
		if err := Validate([]byte(demo), []byte(doc)); (err == nil) != ok {
			t.Errorf("%s: %v, want ok %v", doc, err, ok)
		}
	}
}

func TestAKeywordItDoesNotReadIsRefused(t *testing.T) {
	if err := Validate([]byte(`{"oneOf":[]}`), []byte(`1`)); err == nil {
		t.Fatal("oneOf is not read, and must not pass")
	}
}

func TestDateTime(t *testing.T) {
	s := []byte(`{"type":"string","format":"date-time"}`)
	if Validate(s, []byte(`"2026-12-10T10:00:00Z"`)) != nil || Validate(s, []byte(`"yesterday"`)) == nil {
		t.Fatal("date-time")
	}
}

func TestNotRefusesWhatItNames(t *testing.T) {
	schema := []byte(`{"type":"string","not":{"pattern":"^v[0-9]"}}`)
	if err := Validate(schema, []byte(`"1.2.3"`)); err != nil {
		t.Fatal(err)
	}
	if err := Validate(schema, []byte(`"v1.2.3"`)); err == nil {
		t.Fatal("a value the not schema matches was accepted")
	}
}
