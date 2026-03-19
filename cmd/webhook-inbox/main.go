// Command webhook-inbox stores provider webhooks exactly as they arrive. It is
// experiment code and only accepts sandbox data. It decides nothing about a
// webhook: the checks run later on the stored bytes.
package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	dataDir   = "/data"
	maxBody   = 1 << 20
	minSecret = 32
)

// record is one stored file. Body is base64 in JSON, so no byte is lost.
type record struct {
	ID         string              `json:"id"`
	Provider   string              `json:"provider"`
	ReceivedAt time.Time           `json:"received_at"`
	Headers    map[string][]string `json:"headers"`
	Body       []byte              `json:"body"`
}

func main() {
	log.SetFlags(0)
	if len(os.Args) > 1 {
		if os.Args[1] != "list" || len(os.Args) > 3 {
			log.Fatal("usage: webhook-inbox [list [text in the body]]")
		}
		text := strings.Join(os.Args[2:], "")
		if err := list(os.Stdout, dataDir, text); err != nil {
			log.Fatal(err)
		}
		return
	}
	secret := os.Getenv("WEBHOOK_PATH_SECRET")
	if len(secret) < minSecret {
		log.Fatalf("WEBHOOK_PATH_SECRET needs at least %d characters", minSecret)
	}
	server := &http.Server{
		Addr:           ":8080",
		Handler:        handler(secret, func(r record) error { return store(dataDir, r) }),
		ReadTimeout:    10 * time.Second,
		WriteTimeout:   10 * time.Second,
		IdleTimeout:    time.Minute,
		MaxHeaderBytes: 16 << 10,
	}
	log.Fatal(server.ListenAndServe())
}

// handler answers 2xx only when the webhook is stored, because a provider sends
// it again after any other answer.
func handler(secret string, store func(record) error) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/{secret}/{provider}", func(w http.ResponseWriter, r *http.Request) {
		provider := r.PathValue("provider")
		known := provider == "xendit" || provider == "midtrans" || provider == "doku" || provider == "doku-token"
		// One answer for every mistake, so that nobody learns which part was wrong.
		if subtle.ConstantTimeCompare([]byte(r.PathValue("secret")), []byte(secret)) != 1 || !known || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			status := http.StatusBadRequest
			if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
				status = http.StatusRequestEntityTooLarge
			}
			log.Print(provider, ": refused: ", err)
			w.WriteHeader(status)
			return
		}
		headers := map[string][]string{}
		for name, values := range r.Header {
			headers[strings.ToLower(name)] = values
		}
		now := time.Now().UTC()
		in := record{
			ID:         now.Format("20060102T150405.000000000") + "-" + rand.Text(),
			Provider:   provider,
			ReceivedAt: now,
			Headers:    headers,
			Body:       body,
		}
		if err := store(in); err != nil {
			log.Print(provider, ": not stored: ", err)
			// Midtrans sends again four times after 503, but only once after 500.
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		log.Print(provider, ": stored ", in.ID, ", ", len(body), " bytes")
		// DOKU asks for a token before every SNAP notification and sends it back
		// with the notification. The record ID is the token, so both can be
		// matched later. Like every other check, that does not happen here.
		switch provider {
		case "doku-token":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"responseCode":"2007300","responseMessage":"Successful","accessToken":%q,"tokenType":"Bearer","expiresIn":900}`, in.ID)
		case "doku":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"responseCode":"2000000","responseMessage":"Successful"}`)
		}
	})
	return mux
}

// store syncs the file and its directory, so an accepted webhook survives a
// power cut. The rename keeps a half-written file out of the list.
func store(dir string, r record) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	path := filepath.Join(dir, r.ID+".json")
	if err := writeSynced(path+".tmp", raw); err != nil {
		os.Remove(path + ".tmp")
		return err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func writeSynced(path string, raw []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	return errors.Join(err, f.Sync(), f.Close())
}

// list prints one JSON record per line.
func list(w io.Writer, dir, text string) error {
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return err
	}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var r record
		if err := json.Unmarshal(raw, &r); err != nil {
			return fmt.Errorf("%s: %w", filepath.Base(path), err)
		}
		if bytes.Contains(r.Body, []byte(text)) {
			if _, err := fmt.Fprintf(w, "%s\n", bytes.TrimSpace(raw)); err != nil {
				return err
			}
		}
	}
	return nil
}
