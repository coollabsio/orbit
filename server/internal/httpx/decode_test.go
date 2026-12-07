package httpx

import (
	"net/http/httptest"
	"strings"
	"testing"
)

type decodeTarget struct {
	Name     string        `json:"name"`
	Optional *string       `json:"optional"`
	Private  bool          `json:"private" default:""`
	Icon     Patch[string] `json:"icon"`
}

// DecodeJSON refuses unknown fields and checks required ones: a wrong body is 400, never a silently zero field.
func TestDecodeJSONFollowsSerde(t *testing.T) {
	for _, test := range []struct {
		body, contentType string
		ok                bool
	}{
		{`{"name":"a"}`, "application/json", true},
		{`{"name":"a","optional":null,"private":true,"icon":null}`, "application/json", true},
		{`{"name":"a"}`, "application/vnd.orbit+json; charset=utf-8", true},
		{`{"name":"a"}`, "text/plain", false},
		{`{"name":"a"}`, "", false},
		{`{}`, "application/json", false},
		{`{"name":null}`, "application/json", false},
		{`{"name":"a","private":null}`, "application/json", false},
		{`{"name":"a","extra":1}`, "application/json", false},
		{`{"name":1}`, "application/json", false},
		{`{"name":"a"} {}`, "application/json", false},
		{`null`, "application/json", false},
		{``, "application/json", false},
	} {
		request := httptest.NewRequest("POST", "/", strings.NewReader(test.body))
		request.Header.Set("Content-Type", test.contentType)
		var target decodeTarget
		err := (&Ctx{R: request}).DecodeJSON(&target)
		if (err == nil) != test.ok {
			t.Errorf("%s (%s): err = %v, want ok = %v", test.body, test.contentType, err, test.ok)
		}
	}
}

func TestPatchTellsAbsentFromNull(t *testing.T) {
	decode := func(body string) Patch[string] {
		request := httptest.NewRequest("POST", "/", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		var target decodeTarget
		if err := (&Ctx{R: request}).DecodeJSON(&target); err != nil {
			t.Fatal(err)
		}
		return target.Icon
	}
	if p := decode(`{"name":"a"}`); p.Set {
		t.Errorf("absent: %+v", p)
	}
	if p := decode(`{"name":"a","icon":null}`); !p.Set || p.Value != nil {
		t.Errorf("null: %+v", p)
	}
	if p := decode(`{"name":"a","icon":"x"}`); !p.Set || p.Value == nil || *p.Value != "x" {
		t.Errorf("value: %+v", p)
	}
}

func TestDecodeQueryFollowsSerde(t *testing.T) {
	type query struct {
		ExpectedVersion uint64  `json:"expected_version"`
		Cursor          *string `json:"cursor"`
		Limit           int64   `json:"limit" default:""`
	}
	for _, test := range []struct {
		query string
		ok    bool
	}{
		{"expected_version=3", true},
		{"expected_version=3&cursor=x&limit=10", true},
		{"", false},
		{"expected_version=-1", false},
		{"expected_version=x", false},
		{"expected_version=1&expected_version=2", false},
		{"expected_version=1&other=2", false},
	} {
		var target query
		target.Limit = 50
		err := (&Ctx{R: httptest.NewRequest("GET", "/?"+test.query, nil)}).DecodeQuery(&target)
		if (err == nil) != test.ok {
			t.Errorf("%q: err = %v, want ok = %v", test.query, err, test.ok)
		}
		if test.query == "expected_version=3" && target.Limit != 50 {
			t.Errorf("default limit lost: %d", target.Limit)
		}
	}
}
