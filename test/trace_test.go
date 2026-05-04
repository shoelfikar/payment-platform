package test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"go.opentelemetry.io/otel"
	"google.golang.org/grpc"

	paymentv1 "github.com/shoelfikar/payment-shared/gen/payment/v1"
	providerv1 "github.com/shoelfikar/payment-shared/gen/provider/v1"
	"github.com/shoelfikar/payment-shared/kit/db"
	"github.com/shoelfikar/payment-shared/kit/devcert"
	"github.com/shoelfikar/payment-shared/kit/events"
	"github.com/shoelfikar/payment-shared/kit/rpc"
	"github.com/shoelfikar/payment-shared/kit/telemetry"
)

// phone must not show up in a trace or a log line.
const phone = "+628123456789"

// traceChild plays one service. The real services have no methods yet.
func traceChild(service string) error {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer cancel()
	stop, err := telemetry.Start(ctx, service)
	if err != nil {
		return err
	}
	defer stop()
	switch service {
	case "gateway-service":
		ctx, span := otel.Tracer("test").Start(ctx, "POST /v1/payments")
		defer span.End()
		conn, err := dial("payment-service")
		if err != nil {
			return err
		}
		// payment-service may still be at its migrations, for longer than one attempt to connect takes.
		call, end := context.WithTimeout(ctx, 2*time.Minute)
		defer end()
		res, err := paymentv1.NewPaymentServiceClient(conn).CreatePayment(call, &paymentv1.CreatePaymentRequest{CustomerPhone: phone}, grpc.WaitForReady(true))
		if err != nil {
			return err
		}
		slog.InfoContext(telemetry.With(ctx, "payment_id", res.GetPayment().GetId()), "payment created")
		return nil
	case "payment-service":
		pool, err := db.Open(ctx, os.DirFS("../services/payment-service"))
		if err != nil {
			return err
		}
		conn, err := dial("provider-service")
		if err != nil {
			return err
		}
		go func() { _ = events.Relay(ctx, pool) }()
		return listen(ctx, rpc.Callers{paymentv1.PaymentService_CreatePayment_FullMethodName: {"gateway-service"}}, func(srv *grpc.Server) {
			paymentv1.RegisterPaymentServiceServer(srv, paymentServer{create: func(ctx context.Context, req *paymentv1.CreatePaymentRequest) (*paymentv1.CreatePaymentResponse, error) {
				ctx = telemetry.With(telemetry.With(ctx, "payment_id", "pay1"), "attempt_id", "att1")
				if _, err := providerv1.NewProviderServiceClient(conn).CreateTransaction(ctx, &providerv1.CreateTransactionRequest{ReferenceId: "att1", CustomerPhone: req.GetCustomerPhone()}); err != nil {
					return nil, err
				}
				slog.InfoContext(ctx, "attempt sent")
				return &paymentv1.CreatePaymentResponse{Payment: &paymentv1.Payment{Id: "pay1"}}, write(ctx, pool, event("paid", "pay1"))
			}})
		})
	case "provider-service":
		return listen(ctx, rpc.Callers{providerv1.ProviderService_CreateTransaction_FullMethodName: {"payment-service"}}, func(srv *grpc.Server) {
			providerv1.RegisterProviderServiceServer(srv, providerServer{create: func(ctx context.Context, req *providerv1.CreateTransactionRequest) (*providerv1.CreateTransactionResponse, error) {
				slog.InfoContext(telemetry.With(ctx, "attempt_id", req.GetReferenceId()), "transaction created")
				return &providerv1.CreateTransactionResponse{}, nil
			}})
		})
	}
	pool, err := db.Open(ctx, os.DirFS("../services/notification-service"))
	if err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, "CREATE TABLE applied (n int GENERATED ALWAYS AS IDENTITY, event_id text)"); err != nil {
		return err
	}
	return events.Consume(ctx, pool, "trace", events.PaymentEvents, func(ctx context.Context, e events.Event) (func(pgx.Tx) error, error) {
		if e.ID != "paid-pay1" { // the other tests use this topic too
			return nil, nil
		}
		slog.InfoContext(telemetry.With(ctx, "payment_id", e.Key), "merchant notified")
		return func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, "INSERT INTO applied (event_id) VALUES ($1)", e.ID)
			return err
		}, nil
	})
}

type paymentServer struct {
	paymentv1.UnimplementedPaymentServiceServer
	create func(context.Context, *paymentv1.CreatePaymentRequest) (*paymentv1.CreatePaymentResponse, error)
}

func (s paymentServer) CreatePayment(ctx context.Context, req *paymentv1.CreatePaymentRequest) (*paymentv1.CreatePaymentResponse, error) {
	return s.create(ctx, req)
}

type providerServer struct {
	providerv1.UnimplementedProviderServiceServer
	create func(context.Context, *providerv1.CreateTransactionRequest) (*providerv1.CreateTransactionResponse, error)
}

func (s providerServer) CreateTransaction(ctx context.Context, req *providerv1.CreateTransactionRequest) (*providerv1.CreateTransactionResponse, error) {
	return s.create(ctx, req)
}

func dial(service string) (*grpc.ClientConn, error) {
	return rpc.Dial("passthrough:///"+service+":9090", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "tcp", os.Getenv("CALLS"))
	}))
}

// listen serves on the socket that the parent process opened.
func listen(ctx context.Context, callers rpc.Callers, register func(*grpc.Server)) error {
	srv, err := rpc.NewServer(callers)
	if err != nil {
		return err
	}
	register(srv)
	l, err := net.FileListener(os.NewFile(3, "socket"))
	if err != nil {
		return err
	}
	return rpc.Serve(ctx, srv, l)
}

type span struct {
	SpanID, OperationName, ProcessID string
	References                       []struct{ RefType, SpanID string }
}

// oneTrace follows a payment through four processes and reads it from Jaeger.
func oneTrace(ctx context.Context, t *testing.T, jaeger testcontainers.Container, paymentDB, notificationDB string) {
	otlp, err := jaeger.PortEndpoint(ctx, "4317/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}
	ui, err := jaeger.PortEndpoint(ctx, "16686/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}
	certs := t.TempDir()
	if err := devcert.Write(certs, "gateway-service", "payment-service", "provider-service"); err != nil {
		t.Fatal(err)
	}
	logs := map[string]*bytes.Buffer{}
	start := func(service, calls, database string) (*exec.Cmd, string) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		socket, err := l.(*net.TCPListener).File()
		if err != nil {
			t.Fatal(err)
		}
		defer socket.Close()
		cmd := exec.CommandContext(ctx, os.Args[0])
		cmd.Env = append(os.Environ(), "TRACE_CHILD="+service, "CALLS="+calls, "DATABASE_URL="+database,
			"TLS_DIR="+filepath.Join(certs, service), "OTEL_EXPORTER_OTLP_ENDPOINT="+otlp)
		cmd.ExtraFiles = []*os.File{socket}
		logs[service] = &bytes.Buffer{}
		cmd.Stderr = logs[service]
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		return cmd, l.Addr().String()
	}
	provider, addr := start("provider-service", "", "")
	payment, addr := start("payment-service", addr, paymentDB)
	notification, _ := start("notification-service", "", notificationDB)
	gateway, _ := start("gateway-service", addr, "")
	if err := gateway.Wait(); err != nil {
		// Its log can be read only after it has ended.
		_ = payment.Process.Kill()
		_ = payment.Wait()
		t.Fatalf("%v\n%s%s", err, logs["gateway-service"], logs["payment-service"])
	}
	pool := open(ctx, t, notificationDB)
	eventually(ctx, t, pool, "SELECT EXISTS (SELECT FROM applied)")
	for _, cmd := range []*exec.Cmd{payment, provider, notification} {
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			t.Errorf("%s: %v", cmd.Env, err)
		}
	}

	// Every service logged its line with the same trace ID.
	id := ""
	for service, want := range map[string]string{
		"gateway-service":      `{"msg":"payment created","payment_id":"pay1"}`,
		"payment-service":      `{"msg":"attempt sent","payment_id":"pay1","attempt_id":"att1"}`,
		"provider-service":     `{"msg":"transaction created","attempt_id":"att1"}`,
		"notification-service": `{"msg":"merchant notified","payment_id":"pay1","event_id":"paid-pay1"}`,
	} {
		var fields map[string]string
		if err := json.Unmarshal([]byte(want), &fields); err != nil {
			t.Fatal(err)
		}
		found := false
		for s := bufio.NewScanner(strings.NewReader(logs[service].String())); s.Scan(); {
			var line map[string]any
			if err := json.Unmarshal(s.Bytes(), &line); err != nil {
				t.Errorf("%s: not JSON: %s", service, s.Text())
				continue
			}
			if line["msg"] != fields["msg"] {
				continue
			}
			found = true
			for k, v := range fields {
				if line[k] != v {
					t.Errorf("%s: %s is %v, want %s", service, k, line[k], v)
				}
			}
			got, _ := line["trace_id"].(string)
			if id == "" {
				id = got
			}
			if got == "" || got != id || line["service"] != service {
				t.Errorf("%s: trace %q, want %q: %s", service, got, id, s.Text())
			}
		}
		if !found {
			t.Errorf("%s did not log %s:\n%s", service, fields["msg"], logs[service])
		}
		if strings.Contains(logs[service].String(), phone) {
			t.Errorf("%s logged the phone number", service)
		}
	}

	// Jaeger has the same trace, in one piece.
	want := []string{
		"gateway-service: POST /v1/payments",
		"gateway-service: payment.v1.PaymentService/CreatePayment",
		"payment-service: payment.v1.PaymentService/CreatePayment",
		"payment-service: provider.v1.ProviderService/CreateTransaction",
		"provider-service: provider.v1.ProviderService/CreateTransaction",
		"payment-service: send payment.events.v1",
		"notification-service: process payment.events.v1",
	}
	parents := []string{"", want[0], want[1], want[2], want[3], want[2], want[5]}
	var got map[string]string
	var body bytes.Buffer
	for end := time.Now().Add(30 * time.Second); len(got) < len(want) && time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		body.Reset()
		res, err := http.Get(ui + "/api/traces/" + id)
		if err != nil {
			t.Fatal(err)
		}
		_, err = body.ReadFrom(res.Body)
		res.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		got = tree(t, body.Bytes())
	}
	for i, name := range want {
		if parent, ok := got[name]; !ok || parent != parents[i] {
			t.Errorf("span %q has parent %q (found %v), want %q", name, parent, ok, parents[i])
		}
		delete(got, name)
	}
	if len(got) > 0 {
		t.Errorf("more spans than expected: %v", got)
	}
	if strings.Contains(body.String(), phone) {
		t.Error("the trace has the phone number")
	}
}

// tree returns the parent of each span, both as "service: name".
func tree(t *testing.T, body []byte) map[string]string {
	t.Helper()
	var res struct {
		Data []struct {
			Spans     []span
			Processes map[string]struct{ ServiceName string }
		}
	}
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	parents := map[string]string{}
	for _, trace := range res.Data {
		name := func(s span) string { return trace.Processes[s.ProcessID].ServiceName + ": " + s.OperationName }
		for _, s := range trace.Spans {
			parents[name(s)] = ""
			for _, ref := range s.References {
				i := slices.IndexFunc(trace.Spans, func(p span) bool { return p.SpanID == ref.SpanID })
				if i < 0 {
					parents[name(s)] = fmt.Sprintf("missing span %s", ref.SpanID)
					continue
				}
				parents[name(s)] = name(trace.Spans[i])
			}
		}
	}
	return parents
}

func startJaeger(ctx context.Context, t *testing.T) testcontainers.Container {
	c, err := testcontainers.Run(ctx, "jaegertracing/jaeger:2.23.0",
		testcontainers.WithExposedPorts("4317/tcp", "16686/tcp"),
		testcontainers.WithWaitStrategy(wait.ForHTTP("/").WithPort("16686/tcp"), wait.ForListeningPort("4317/tcp")))
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Error(err)
	}
	return c
}
