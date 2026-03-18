package dropproxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func start(t *testing.T, target string, record func(Record)) *httptest.Server {
	t.Helper()
	u, err := url.Parse(target)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(u, record))
	t.Cleanup(srv.Close)
	return srv
}

func TestResponseIsRecordedThenLost(t *testing.T) {
	got := make(chan string, 1)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		user, _, _ := r.BasicAuth()
		got <- user + " " + string(body)
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte(`{"id":"pay-1"}`))
	}))
	defer provider.Close()
	records := make(chan Record, 1)
	proxy := start(t, provider.URL, func(r Record) { records <- r })

	req, err := http.NewRequest(http.MethodPost, proxy.URL+"/charge", strings.NewReader("order-1"))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("key-1", "")
	if res, err := proxy.Client().Do(req); err == nil {
		res.Body.Close()
		t.Fatalf("the caller got status %d", res.StatusCode)
	}
	if g := <-got; g != "key-1 order-1" {
		t.Errorf("provider got %q", g)
	}
	r := <-records
	if r.StatusCode != 201 || r.Path != "/charge" || r.Body != `{"id":"pay-1"}` {
		t.Fatalf("record = %+v", r)
	}
	saved, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if s := string(saved); strings.Contains(s, "key-1") || strings.Contains(s, req.Header.Get("Authorization")) {
		t.Errorf("record holds the credentials: %s", s)
	}
}

func TestUnreachableProviderIsNotALostResponse(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	proxy := start(t, gone.URL, func(Record) { t.Error("recorded an answer that does not exist") })
	res, err := proxy.Client().Get(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusBadGateway {
		t.Errorf("status = %d", res.StatusCode)
	}
}
