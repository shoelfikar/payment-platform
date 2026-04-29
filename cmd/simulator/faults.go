package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// controlAddress is only for the fault command, which runs next to the simulator.
const controlAddress = "127.0.0.1:8081"

const faultUsage = `usage: simulator fault [-provider midtrans|doku] [-on create|find|refund|token] [-times n] <fault>

  slow 30s   start to work on a request only after this time
  fail 503   answer with this HTTP status, and do nothing else
  drop       do the work, then cut the connection without an answer
  twice      send each webhook two times at once (not with -on)

Without options, a fault is for every request of every provider until "off".
Midtrans also sends a webhook for a new payment, and -times counts it.

  simulator fault        show what is on
  simulator fault off    turn everything off`

// fault breaks the simulator on purpose.
type fault struct {
	Kind         string // slow, fail, drop or twice
	Provider, On string // empty for all
	Delay        time.Duration
	Code         int
	Times        int // 0 is until someone turns it off
}

func (f fault) String() string {
	out := f.Kind
	switch f.Kind {
	case "slow":
		out += " " + f.Delay.String()
	case "fail":
		out += " " + strconv.Itoa(f.Code)
	}
	out += ", provider " + cmp.Or(f.Provider, "all")
	if f.Kind != "twice" {
		out += ", on " + cmp.Or(f.On, "all")
	}
	if f.Times > 0 {
		out += fmt.Sprintf(", %d left", f.Times)
	}
	return out
}

func (f fault) check() error {
	switch {
	case !slices.Contains([]string{"slow", "fail", "drop", "twice"}, f.Kind):
		return fmt.Errorf("unknown fault %q", f.Kind)
	case !slices.Contains([]string{"", "midtrans", "doku"}, f.Provider):
		return fmt.Errorf("unknown provider %q", f.Provider)
	case !slices.Contains([]string{"", "create", "find", "refund", "token"}, f.On):
		return fmt.Errorf("unknown request %q", f.On)
	case f.Kind == "twice" && f.On != "":
		return errors.New("twice is for webhooks, so it takes no -on")
	case f.Kind == "slow" && f.Delay <= 0:
		return errors.New("slow needs a time, such as 30s")
	case f.Kind == "fail" && (f.Code < 400 || f.Code > 599):
		return errors.New("fail needs an HTTP status from 400 to 599")
	case f.Times < 0:
		return errors.New("-times cannot be negative")
	}
	return nil
}

// faults are those that are on. The first one that fits is used.
type faults struct {
	mu     sync.Mutex
	active []*fault
}

// hit returns the fault of this kind for a request, or nil, and counts it.
func (f *faults) hit(kind, provider, on string) *fault {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, one := range f.active {
		if one.Kind != kind || one.Provider != "" && one.Provider != provider || one.On != "" && one.On != on {
			continue
		}
		if one.Times == 1 {
			f.active = slices.Delete(f.active, i, i+1)
		} else if one.Times > 1 {
			one.Times--
		}
		log.Println("fault:", kind, provider, on)
		return one
	}
	return nil
}

// webhooks is how many times a provider sends a new webhook.
func (f *faults) webhooks(provider string) int {
	if f.hit("twice", provider, "webhook") != nil {
		return 2
	}
	return 1
}

// wrap adds the faults to the handler of a request.
func (f *faults) wrap(provider, on string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		slow, fail := f.hit("slow", provider, on), f.hit("fail", provider, on)
		var drop *fault
		if fail == nil {
			drop = f.hit("drop", provider, on)
		}
		if slow != nil {
			// The provider has the request, so it goes on without the caller.
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
			if err != nil {
				http.Error(w, "the body did not arrive", http.StatusBadRequest)
				return
			}
			r = r.WithContext(context.WithoutCancel(r.Context()))
			r.Body = io.NopCloser(bytes.NewReader(body))
			time.Sleep(slow.Delay)
		}
		if fail != nil {
			http.Error(w, "failed on purpose", fail.Code)
			return
		}
		if drop != nil {
			next(nowhere{}, r)
			panic(http.ErrAbortHandler) // closes the connection without an answer
		}
		next(w, r)
	}
}

// nowhere loses an answer.
type nowhere struct{}

func (nowhere) Header() http.Header         { return http.Header{} }
func (nowhere) Write(b []byte) (int, error) { return len(b), nil }
func (nowhere) WriteHeader(int)             {}

// ServeHTTP is for the fault command. Each answer is the list after the request.
func (f *faults) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in *fault
	if r.Method == http.MethodPost {
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in == nil {
			http.Error(w, "the body is not a fault", http.StatusBadRequest)
			return
		}
		if err := in.check(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case in != nil:
		f.active = append(f.active, in)
	case r.Method == http.MethodDelete:
		f.active = nil
	}
	if len(f.active) == 0 {
		fmt.Fprintln(w, "no faults")
	}
	for _, one := range f.active {
		fmt.Fprintln(w, one)
	}
}

// faultCommand asks a running simulator at url to change its faults.
func faultCommand(args []string, url string, out io.Writer) error {
	var f fault
	flags := flag.NewFlagSet("fault", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&f.Provider, "provider", "", "")
	flags.StringVar(&f.On, "on", "", "")
	flags.IntVar(&f.Times, "times", 0, "")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, faultUsage)
	}
	method, rest := http.MethodPost, flags.Args()
	var err error
	switch {
	case len(args) == 0:
		method = http.MethodGet
	case slices.Equal(args, []string{"off"}):
		method = http.MethodDelete
	case len(rest) == 2 && rest[0] == "slow":
		f.Delay, err = time.ParseDuration(rest[1])
	case len(rest) == 2 && rest[0] == "fail":
		f.Code, err = strconv.Atoi(rest[1])
	case len(rest) == 1 && (rest[0] == "drop" || rest[0] == "twice"):
	default:
		err = errors.New("which fault?")
	}
	if err != nil {
		return fmt.Errorf("%w\n%s", err, faultUsage)
	}
	if method == http.MethodPost {
		f.Kind = rest[0]
	}
	body, err := json.Marshal(f)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	res, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	answer, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return errors.New(strings.TrimSpace(string(answer)))
	}
	_, err = out.Write(answer)
	return err
}
