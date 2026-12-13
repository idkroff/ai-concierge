package orgsearch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type fake struct{ calls int }

func (f *fake) RoundTrip(*http.Request) (*http.Response, error) {
	f.calls++
	return &http.Response{StatusCode: 429, Body: io.NopCloser(strings.NewReader(""))}, nil
}
func TestRetryRequiresBudget(t *testing.T) {
	r := New("test", "test", nil)
	transport := &fake{}
	r.client.Transport = transport
	denied := errors.New("limit")
	count := 0
	r.Reserve = func() error {
		count++
		if count > 1 {
			return denied
		}
		return nil
	}
	if _, e := r.Resolve(context.Background(), "demo"); !errors.Is(e, denied) || transport.calls != 1 || count != 2 {
		t.Fatalf("request count %d reservations %d err %v", transport.calls, count, e)
	}
}
