package notify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestLinkReplacesProvidersForTheSameMuxplane(t *testing.T) {
	var direct, other, linked int
	muxplane := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { direct++ }))
	defer muxplane.Close()
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { other++ }))
	defer elsewhere.Close()
	connected := true
	service, err := New(Options{
		Providers: []ProviderConfig{
			{Type: "webhook", URL: muxplane.URL + "/api/op/machines/dev/notify"},
			{Type: "webhook", URL: elsewhere.URL},
		},
		Link: &Link{URL: muxplane.URL, NotifyPath: "/api/op/notify", Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			if !connected {
				return nil, errors.New("down")
			}
			var body struct {
				Event string `json:"event"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Event != "session.question" || r.URL.Path != "/api/op/notify" {
				t.Errorf("link got %s %+v, %v", r.URL, body, err)
			}
			linked++
			return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody}, nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	notify := func(kind Type, session string) {
		t.Helper()
		if err := service.Notifier.Send(context.Background(), Notification{Type: kind, SessionID: session, Question: "?"}); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(when string, wantLinked, wantDirect, wantOther int) {
		t.Helper()
		if linked != wantLinked || direct != wantDirect || other != wantOther {
			t.Fatalf("%s: link %d, webhook %d, other %d; want %d, %d, %d", when, linked, direct, other, wantLinked, wantDirect, wantOther)
		}
	}
	notify(TypeQuestion, "one")
	expect("connected", 1, 0, 1)
	connected = false
	notify(TypeQuestion, "two")
	expect("disconnected", 1, 1, 2)
	connected = true
	notify(TypeQuota, "quota")
	expect("quota from muxplane", 1, 2, 3)
}

func TestSameServer(t *testing.T) {
	for _, test := range []struct {
		a, b string
		want bool
	}{
		{"https://MX.example/notify", "https://mx.example:443", true},
		{"http://mx.example", "https://mx.example", false},
		{"http://mx.example:8080", "http://mx.example", false},
		{"", "", false},
	} {
		if got := sameServer(test.a, test.b); got != test.want {
			t.Errorf("sameServer(%q, %q) = %v", test.a, test.b, got)
		}
	}
}
