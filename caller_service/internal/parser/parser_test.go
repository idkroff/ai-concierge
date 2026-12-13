package parser

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"concierge/internal/orgsearch"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type lookup struct{ count int }

func (l *lookup) Resolve(_ context.Context, q string) (*orgsearch.Result, error) {
	l.count++
	return &orgsearch.Result{Phone: "74950000000", DisplayName: q}, nil
}
func TestStructuredPreview(t *testing.T) {
	resolver := &lookup{}
	p := New("test", "folder", resolver)
	reply := Result{PhoneNumber: "70000000000", Context: "столик на двоих"}
	p.client.Transport = transport(func(r *http.Request) (*http.Response, error) {
		var req struct {
			Model  string
			Effort string `json:"reasoning_effort"`
		}
		if r.URL.String() != endpoint || r.Header.Get("Authorization") != "Bearer test" || r.Header.Get("x-folder-id") != "folder" || r.Header.Get("x-data-logging-enabled") != "false" || json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != "gpt://folder/qwen3.6-35b-a3b" || req.Effort != "none" {
			t.Error("wrong request")
		}
		data, _ := json.Marshal(reply)
		quoted, _ := json.Marshal(string(data))
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":` + string(quoted) + `}}]}`))}, nil
	})
	for _, s := range []string{"8 (495) 000-00-00 столик", "позвони +7 495 000 00 00"} {
		v, e := p.Parse(context.Background(), s)
		if e != nil || v.PhoneNumber != "74950000000" || resolver.count != 0 {
			t.Fatalf("%v %v", v, e)
		}
	}
	if _, e := p.Parse(context.Background(), "столик"); e == nil {
		t.Fatal("accepted invented phone")
	}
	reply.PhoneNumber = ""
	reply.Organization = "Демо"
	v, e := p.Parse(context.Background(), "столик в Демо")
	if e != nil || resolver.count != 1 || v.DisplayName != "Демо" {
		t.Fatal(e)
	}
}
