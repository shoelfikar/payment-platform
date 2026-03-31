package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testSecret = "0123456789abcdef0123456789abcdef"

func post(h http.Handler, method, path string, body []byte) int {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("X-Callback-Token", "token-1")
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	return res.Code
}

func stored(t *testing.T, dir, text string) []record {
	t.Helper()
	var out bytes.Buffer
	if err := list(&out, dir, text); err != nil {
		t.Fatal(err)
	}
	var all []record
	for line := range strings.Lines(out.String()) {
		var r record
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		all = append(all, r)
	}
	return all
}

func TestStoresExactBytesAndKeepsDuplicates(t *testing.T) {
	dir := t.TempDir()
	h := handler(testSecret, func(r record) error { return store(dir, r) })
	body := []byte("{ \"id\":\"ref-1\" }\r\n\x00\xff")
	for range 2 {
		if code := post(h, http.MethodPost, "/"+testSecret+"/xendit", body); code != http.StatusOK {
			t.Fatalf("HTTP %d", code)
		}
	}
	if code := post(h, http.MethodPost, "/"+testSecret+"/midtrans", []byte("ref-2")); code != http.StatusOK {
		t.Fatalf("HTTP %d", code)
	}
	got := stored(t, dir, "ref-1")
	if len(got) != 2 || got[0].ID == got[1].ID {
		t.Fatalf("stored %d webhooks, want both copies", len(got))
	}
	r := got[0]
	if !bytes.Equal(r.Body, body) || r.Provider != "xendit" || r.ReceivedAt.IsZero() || r.Headers["x-callback-token"][0] != "token-1" {
		t.Errorf("record = %+v", r)
	}
	if all := stored(t, dir, ""); len(all) != 3 {
		t.Errorf("listed %d webhooks without a filter, want 3", len(all))
	}
}

func TestRefusesEverythingElse(t *testing.T) {
	calls := 0
	h := handler(testSecret, func(record) error { calls++; return nil })
	for _, c := range []struct {
		method, path string
		size, want   int
	}{
		{http.MethodGet, "/" + testSecret + "/xendit", 1, http.StatusNotFound},
		{http.MethodPost, "/" + testSecret[1:] + "x/xendit", 1, http.StatusNotFound},
		{http.MethodPost, "/" + testSecret + "/other", 1, http.StatusNotFound},
		{http.MethodPost, "/" + testSecret, 1, http.StatusNotFound},
		{http.MethodPost, "/", 1, http.StatusNotFound},
		{http.MethodPost, "/" + testSecret + "/xendit", maxBody + 1, http.StatusRequestEntityTooLarge},
	} {
		if code := post(h, c.method, c.path, make([]byte, c.size)); code != c.want {
			t.Errorf("%s with %d bytes: HTTP %d, want %d", c.method, c.size, code, c.want)
		}
	}
	if calls != 0 {
		t.Errorf("stored %d refused webhooks", calls)
	}
	if code := post(h, http.MethodPost, "/"+testSecret+"/xendit", make([]byte, maxBody)); code != http.StatusOK {
		t.Errorf("the largest allowed body gives HTTP %d", code)
	}
}

func TestFailedWriteIsNotAccepted(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	for name, save := range map[string]func(record) error{
		"error":        func(record) error { return errors.New("disk full") },
		"no directory": func(r record) error { return store(missing, r) },
	} {
		if code := post(handler(testSecret, save), http.MethodPost, "/"+testSecret+"/xendit", []byte("{}")); code != http.StatusServiceUnavailable {
			t.Errorf("%s: HTTP %d, want 503", name, code)
		}
	}
}

func TestListSkipsUnfinishedFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.json.tmp"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := stored(t, dir, ""); len(got) != 0 {
		t.Errorf("listed %+v", got)
	}
}

func TestDokuGetsTheRecordIDAsToken(t *testing.T) {
	var saved record
	h := handler(testSecret, func(r record) error { saved = r; return nil })
	res := httptest.NewRecorder()
	h.ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/"+testSecret+"/doku-token", strings.NewReader("{}")))
	var answer struct {
		Token string `json:"accessToken"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &answer); err != nil || answer.Token == "" || answer.Token != saved.ID {
		t.Errorf("answer = %s, record = %q, %v", res.Body, saved.ID, err)
	}
}
