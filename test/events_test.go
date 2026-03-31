package test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/shoelfikar/payment-shared/kit/db"
	"github.com/shoelfikar/payment-shared/kit/events"
)

// TestMain also runs the processes that TestEvents starts.
func TestMain(m *testing.M) {
	var err error
	if mode := os.Getenv("EVENTS_CHILD"); mode != "" {
		err = child(mode)
	} else if service := os.Getenv("TRACE_CHILD"); service != "" {
		err = traceChild(service)
	} else {
		os.Exit(m.Run())
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func child(mode string) error {
	ctx := context.Background()
	pool, err := db.Open(ctx, os.DirFS("../services/payment-service"))
	if err != nil {
		return err
	}
	switch mode {
	case "write":
		if err := write(ctx, pool, event("a", os.Getenv("ROUND")), event("b", os.Getenv("ROUND"))); err != nil {
			return err
		}
		return syscall.Kill(os.Getpid(), syscall.SIGKILL)
	case "relay":
		return events.Relay(ctx, pool)
	}
	return events.Consume(ctx, pool, os.Getenv("ROUND"), events.PaymentEvents, func(ctx context.Context, e events.Event) (func(pgx.Tx) error, error) {
		_, err := pool.Exec(ctx, "INSERT INTO seen VALUES ($1)", e.ID)
		return func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "INSERT INTO applied (event_id) VALUES ($1)", e.ID); err != nil {
				return err
			}
			if e.ID == os.Getenv("HOLD") {
				_, err := tx.Exec(ctx, "SELECT pg_sleep(20)")
				return err
			}
			return nil
		}, err
	})
}

func event(name, key string) events.Event {
	return events.Event{ID: name + "-" + key, Topic: events.PaymentEvents, Key: key, Value: []byte(name)}
}

func write(ctx context.Context, pool *pgxpool.Pool, list ...events.Event) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		for _, e := range list {
			if err := events.Write(ctx, tx, e); err != nil {
				return err
			}
		}
		return nil
	})
}

func TestEvents(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	t.Cleanup(cancel)
	var addr string
	var admin *pgxpool.Pool
	var starting sync.WaitGroup
	starting.Go(func() {
		c, err := postgres.Run(ctx, "postgres:17.5-alpine", postgres.BasicWaitStrategies(), testcontainers.WithCmdArgs("-c", "max_connections=300", "-c", "fsync=off"))
		testcontainers.CleanupContainer(t, c)
		if err != nil {
			t.Error(err)
			return
		}
		if addr, err = c.Endpoint(ctx, ""); err != nil {
			t.Error(err)
		}
	})
	starting.Go(func() { t.Setenv("KAFKA_BROKERS", startKafka(ctx, t)) })
	var jaeger testcontainers.Container
	starting.Go(func() { jaeger = startJaeger(ctx, t) })
	starting.Wait()
	if t.Failed() {
		return
	}
	url := func(name string) string {
		return fmt.Sprintf("postgres://postgres:postgres@%s/%s?sslmode=disable&pool_max_conns=4", addr, name)
	}
	admin = open(ctx, t, url("postgres"))
	database := func(t *testing.T, name string) string {
		if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
			t.Fatal(err)
		}
		return url(name)
	}

	migrated := func(service string) *pgxpool.Pool {
		t.Setenv("DATABASE_URL", database(t, service))
		pool, err := db.Open(ctx, os.DirFS("../services/"+service+"-service"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		return pool
	}
	from, to := migrated("webhook"), migrated("notification")

	t.Run("flow", func(t *testing.T) {
		t.Parallel()
		flow(ctx, t, admin, from, to)
	})
	t.Run("trace", func(t *testing.T) {
		t.Parallel()
		oneTrace(ctx, t, jaeger, database(t, "trace_payment"), database(t, "trace_notification"))
	})
	for i := range 20 {
		name := fmt.Sprintf("round%d", i)
		t.Run("kill/"+name, func(t *testing.T) {
			t.Parallel()
			kill(ctx, t, name, database(t, name))
		})
	}
}

// kill stops a process with SIGKILL at each point where an event could get lost
// or be applied twice.
func kill(ctx context.Context, t *testing.T, round, url string) {
	start := func(mode, hold string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0])
		cmd.Env = append(os.Environ(), "EVENTS_CHILD="+mode, "ROUND="+round, "HOLD="+hold, "DATABASE_URL="+url)
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		return cmd
	}
	stop := func(cmd *exec.Cmd) {
		if err := cmd.Process.Kill(); err != nil {
			t.Fatalf("the process ended too early: %v", err)
		}
		_ = cmd.Wait()
	}
	pool := open(ctx, t, url)

	// After the commit, before the send.
	_ = start("write", "").Wait()
	if n := count(ctx, t, pool, "outbox"); n != 2 {
		t.Fatalf("outbox has %d events, want 2", n)
	}
	if _, err := pool.Exec(ctx, "CREATE TABLE seen (event_id text); CREATE TABLE applied (n int GENERATED ALWAYS AS IDENTITY, event_id text)"); err != nil {
		t.Fatal(err)
	}

	// After the send, before the delete. The lock holds up the delete.
	lock, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock.Exec(ctx, "LOCK TABLE outbox IN SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	sender := start("relay", "")
	eventually(ctx, t, pool, "SELECT EXISTS (SELECT FROM pg_locks WHERE relation = 'outbox'::regclass AND NOT granted)")
	stop(sender)
	if err := lock.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(ctx, t, pool, "outbox"); n != 2 {
		t.Fatalf("outbox has %d events, want 2", n)
	}
	start("relay", "")
	eventually(ctx, t, pool, "SELECT NOT EXISTS (SELECT FROM outbox)")

	// Event a is applied but its offset is not committed. Event b is in the
	// middle of its transaction.
	receiver := start("consume", "b-"+round)
	eventually(ctx, t, pool, "SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND query = 'SELECT pg_sleep(20)')")
	stop(receiver)
	if got := applied(ctx, t, pool, round); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("applied %v, want only a", got)
	}
	start("consume", "")
	// Once c is applied, every copy of a and b was read before it.
	if err := write(ctx, pool, event("c", round)); err != nil {
		t.Fatal(err)
	}
	eventually(ctx, t, pool, "SELECT EXISTS (SELECT FROM applied WHERE event_id = 'c-"+round+"')")
	if got := applied(ctx, t, pool, round); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("applied %v, want a, b, c", got)
	}
	// Without repeated events this test would prove nothing.
	for _, name := range []string{"a-", "b-"} {
		if n := count(ctx, t, pool, "seen WHERE event_id = '"+name+round+"'"); n < 3 {
			t.Errorf("event %s arrived %d times, want at least 3", name+round, n)
		}
	}
}

// flow sends events from webhook-service to notification-service.
func flow(ctx context.Context, t *testing.T, admin, from, to *pgxpool.Pool) {
	if _, err := to.Exec(ctx, "CREATE TABLE applied (n int GENERATED ALWAYS AS IDENTITY, event_id text)"); err != nil {
		t.Fatal(err)
	}
	k, err := kgo.NewClient(kgo.SeedBrokers(os.Getenv("KAFKA_BROKERS")), kgo.ConsumeTopics(events.ProviderEvents+".dlq"), kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()

	run, stop := context.WithCancel(ctx)
	var running sync.WaitGroup
	defer func() { stop(); running.Wait() }()
	var mu sync.Mutex
	tries := map[string]int{}
	for range 2 { // as with two instances of a service
		running.Go(func() {
			if err := events.Relay(run, from); err != nil {
				t.Error(err)
			}
		})
	}
	running.Go(func() {
		err := events.Consume(run, to, "notification", events.ProviderEvents, func(ctx context.Context, e events.Event) (func(pgx.Tx) error, error) {
			mu.Lock()
			tries[e.ID]++
			try := tries[e.ID]
			mu.Unlock()
			switch {
			case strings.HasPrefix(e.ID, "broken"):
				return nil, errors.New("cannot read this")
			case strings.HasPrefix(e.ID, "panic"):
				panic("boom")
			case strings.HasPrefix(e.ID, "down") && try <= 6:
				return nil, fmt.Errorf("get status: %w", status.Error(codes.Unavailable, "service is down"))
			}
			return func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, "INSERT INTO applied (event_id) VALUES ($1)", e.ID)
				return err
			}, nil
		})
		if err != nil {
			t.Error(err)
		}
	})

	provider := func(name, key string) events.Event {
		e := event(name, key)
		e.Topic = events.ProviderEvents
		return e
	}
	for _, bad := range []events.Event{{Topic: events.ProviderEvents}, {ID: "x", Topic: "unknown"}, {ID: "x", Topic: events.ProviderEvents, Value: make([]byte, 600<<10)}} {
		if write(ctx, from, bad) == nil {
			t.Errorf("event %q for %q was accepted", bad.ID, bad.Topic)
		}
	}
	// Each bad event sits in front of a good one with the same key.
	list := []events.Event{provider("broken", "k0"), provider("panic", "k1"), provider("down", "k2")}
	for n := range 10 {
		for key := range 30 {
			list = append(list, provider(fmt.Sprint(n), fmt.Sprintf("k%d", key)))
		}
	}
	if err := write(ctx, from, list...); err != nil {
		t.Fatal(err)
	}
	eventually(ctx, t, to, "SELECT count(*) = 301 FROM applied")
	for key := range 30 {
		want := []string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9"}
		if key == 2 {
			want = append([]string{"down"}, want...)
		}
		if got := applied(ctx, t, to, fmt.Sprintf("k%d", key)); !slices.Equal(got, want) {
			t.Errorf("k%d: applied %v", key, got)
		}
	}

	// A repeated event and one without an ID, sent by something else.
	again := &kgo.Record{Topic: events.ProviderEvents, Key: []byte("k5"), Value: []byte("0"), Headers: []kgo.RecordHeader{{Key: "event_id", Value: []byte("0-k5")}}}
	if err := k.ProduceSync(ctx, again, &kgo.Record{Topic: events.ProviderEvents, Key: []byte("k5"), Value: []byte("no id")}).FirstErr(); err != nil {
		t.Fatal(err)
	}
	dead := map[string]string{}
	for len(dead) < 3 && ctx.Err() == nil {
		k.PollFetches(ctx).EachRecord(func(r *kgo.Record) {
			for _, h := range r.Headers {
				if h.Key == "error" {
					dead[string(r.Value)] = string(h.Value)
				}
			}
		})
	}
	if dead["broken"] != "cannot read this" || dead["panic"] != "panic: boom" || dead["no id"] != "event has no ID" {
		t.Errorf("dead letters: %v", dead)
	}
	if tries["broken-k0"] != 5 || tries["0-k5"] != 2 {
		t.Errorf("broken event tried %d times and repeated event %d times", tries["broken-k0"], tries["0-k5"])
	}

	// The database of the receiver is away for longer than all tries together.
	for _, q := range []string{"ALTER DATABASE notification ALLOW_CONNECTIONS false", "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = 'notification'"} {
		if _, err := admin.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := write(ctx, from, provider("late", "k5")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(6 * time.Second)
	if _, err := admin.Exec(ctx, "ALTER DATABASE notification ALLOW_CONNECTIONS true"); err != nil {
		t.Fatal(err)
	}
	eventually(ctx, t, to, "SELECT EXISTS (SELECT FROM applied WHERE event_id = 'late-k5')")
	if n := count(ctx, t, to, "applied"); n != 302 {
		t.Errorf("applied %d events, want 302", n)
	}
}

func startKafka(ctx context.Context, t *testing.T) string {
	// Kafka must know its public port, which exists only after the start.
	c, err := testcontainers.Run(ctx, "apache/kafka:4.3.2",
		testcontainers.WithExposedPorts("9092/tcp"),
		testcontainers.WithEnv(map[string]string{
			"KAFKA_NODE_ID":                          "1",
			"KAFKA_PROCESS_ROLES":                    "broker,controller",
			"KAFKA_LISTENERS":                        "PLAINTEXT://:9092,CONTROLLER://:9093",
			"KAFKA_LISTENER_SECURITY_PROTOCOL_MAP":   "PLAINTEXT:PLAINTEXT,CONTROLLER:PLAINTEXT",
			"KAFKA_CONTROLLER_LISTENER_NAMES":        "CONTROLLER",
			"KAFKA_CONTROLLER_QUORUM_VOTERS":         "1@localhost:9093",
			"KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR": "1",
			"KAFKA_GROUP_INITIAL_REBALANCE_DELAY_MS": "0",
			"KAFKA_AUTO_CREATE_TOPICS_ENABLE":        "false",
			"KAFKA_HEAP_OPTS":                        "-Xms256m -Xmx384m",
		}),
		testcontainers.WithEntrypoint("sh", "-c", "until [ -f /tmp/address ]; do sleep 0.1; done; KAFKA_ADVERTISED_LISTENERS=PLAINTEXT://$(cat /tmp/address) exec /etc/kafka/docker/run"))
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Error(err)
		return ""
	}
	addr, err := c.PortEndpoint(ctx, "9092/tcp", "")
	if err == nil {
		err = c.CopyToContainer(ctx, []byte(addr), "/tmp/address", 0o644)
	}
	if err == nil {
		err = wait.ForLog("Kafka Server started").WithStartupTimeout(2*time.Minute).WaitUntilReady(ctx, c)
	}
	if err != nil {
		t.Error(err)
	}
	return addr
}

func open(ctx context.Context, t *testing.T, url string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func eventually(ctx context.Context, t *testing.T, pool *pgxpool.Pool, query string) {
	t.Helper()
	var ok bool
	var err error
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if err = pool.QueryRow(ctx, query).Scan(&ok); ok {
			return
		}
	}
	t.Fatalf("still not true after a minute: %s (%v)", query, err)
}

func count(ctx context.Context, t *testing.T, pool *pgxpool.Pool, from string) (n int) {
	t.Helper()
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+from).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// applied returns the names of the events of a key in the order of applying.
func applied(ctx context.Context, t *testing.T, pool *pgxpool.Pool, key string) []string {
	t.Helper()
	rows, _ := pool.Query(ctx, "SELECT split_part(event_id, '-', 1) FROM applied WHERE split_part(event_id, '-', 2) = $1 ORDER BY n", key)
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return names
}
