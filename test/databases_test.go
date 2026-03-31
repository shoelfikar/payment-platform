package test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/shoelfikar/payment-shared/kit/db"
)

var services = []string{"gateway", "webhook", "payment", "provider", "notification"}

// TestDatabases runs the real script and the real migrations of each service.
func TestDatabases(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	c, err := postgres.Run(ctx, "postgres:17.5-alpine", postgres.BasicWaitStrategies())
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := c.Endpoint(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	admin, err := pgx.Connect(ctx, fmt.Sprintf("postgres://postgres:postgres@%s/postgres?sslmode=disable", addr))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	// The database of another application, as on a shared server.
	for _, q := range []string{"CREATE DATABASE other_app", "ALTER SYSTEM SET log_statement = 'all'", "SELECT pg_reload_conf()"} {
		if _, err := admin.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}

	create := func(suffix string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "../scripts/create-databases.sh")
		cmd.Env = append(os.Environ(), "DATABASE_CONTAINER="+c.GetContainerID(), "DATABASE_SUPERUSER=postgres")
		for _, s := range services {
			cmd.Env = append(cmd.Env, strings.ToUpper(s)+"_DB_PASSWORD="+s+suffix)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	url := func(user, database string) string {
		return fmt.Sprintf("postgres://payment_%s:%sSecret2@%s/%s?sslmode=disable", user, user, addr, database)
	}
	create("Secret1")
	create("Secret2") // a second run changes the passwords and nothing else

	for _, s := range services {
		t.Setenv("DATABASE_URL", url(s, "payment_"+s))
		for range 2 { // the second start has nothing left to do
			pool, err := db.Open(ctx, os.DirFS("../services/"+s+"-service"))
			if err != nil {
				t.Fatalf("%s: %v", s, err)
			}
			if _, err := pool.Exec(ctx, "CREATE TABLE IF NOT EXISTS secret AS SELECT 1 AS id"); err != nil {
				t.Fatalf("%s: %v", s, err)
			}
			pool.Close()
		}
	}

	for _, user := range services {
		for _, owner := range services {
			conn, err := pgx.Connect(ctx, url(user, "payment_"+owner))
			if user == owner {
				if err != nil {
					t.Errorf("%s cannot use its own database: %v", user, err)
				} else {
					conn.Close(ctx)
				}
				continue
			}
			if err == nil {
				conn.Close(ctx)
			}
			if !denied(err) {
				t.Errorf("%s connects to the database of %s: %v", user, owner, err)
			}
		}
	}

	t.Run("migrations close the schema", func(t *testing.T) {
		// Even with a connection, another user finds no table.
		if _, err := admin.Exec(ctx, "GRANT CONNECT ON DATABASE payment_payment TO payment_gateway"); err != nil {
			t.Fatal(err)
		}
		conn, err := pgx.Connect(ctx, url("gateway", "payment_payment"))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, "SELECT * FROM public.secret"); !denied(err) {
			t.Errorf("got %v", err)
		}
	})

	t.Run("limited rights", func(t *testing.T) {
		conn, err := pgx.Connect(ctx, url("payment", "payment_payment"))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		for _, q := range []string{"CREATE DATABASE payment_more", "CREATE ROLE payment_more", "SELECT pg_read_file('/etc/passwd')", "SELECT * FROM pg_authid"} {
			if _, err := conn.Exec(ctx, q); !denied(err) {
				t.Errorf("%s: %v", q, err)
			}
		}
	})

	t.Run("at most ten connections", func(t *testing.T) {
		var open []*pgx.Conn
		defer func() {
			for _, c := range open {
				c.Close(ctx)
			}
		}()
		for {
			conn, err := pgx.Connect(ctx, url("webhook", "payment_webhook"))
			if err != nil {
				if e := new(pgconn.PgError); !errors.As(err, &e) || e.Code != "53300" {
					t.Fatal(err)
				}
				break
			}
			if open = append(open, conn); len(open) > 10 {
				break
			}
		}
		if len(open) != 10 {
			t.Errorf("opened %d connections", len(open))
		}
	})

	t.Run("passwords stay out of the log", func(t *testing.T) {
		out, err := exec.CommandContext(ctx, "docker", "logs", c.GetContainerID()).CombinedOutput()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(out), "statement:") {
			t.Fatal("the log has no statements, so this proves nothing")
		}
		if strings.Contains(string(out), "Secret1") || strings.Contains(string(out), "Secret2") {
			t.Error("the log has a password")
		}
	})

	t.Run("instances that start together", func(t *testing.T) {
		// Without a lock, two of these would create the same table.
		files := fstest.MapFS{"migrations/00002_slow.sql": {Data: []byte("-- +goose Up\nSELECT pg_sleep(0.3);\nCREATE TABLE once (id int);\n")}}
		old, err := fs.ReadFile(os.DirFS("../services/provider-service"), "migrations/00001_close_public_schema.sql")
		if err != nil {
			t.Fatal(err)
		}
		files["migrations/00001_close_public_schema.sql"] = &fstest.MapFile{Data: old}
		t.Setenv("DATABASE_URL", url("provider", "payment_provider"))
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				pool, err := db.Open(ctx, files)
				if err != nil {
					t.Error(err)
					return
				}
				pool.Close()
			})
		}
		wg.Wait()
	})
}

// denied reports whether Postgres refused err for missing rights.
func denied(err error) bool {
	e := new(pgconn.PgError)
	return errors.As(err, &e) && e.Code == "42501"
}
