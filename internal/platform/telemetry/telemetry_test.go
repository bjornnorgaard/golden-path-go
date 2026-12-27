package telemetry

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
)

// collector is a minimal OTLP/gRPC collector recording what it receives.
type collector struct {
	collogs.UnimplementedLogsServiceServer
	mu     sync.Mutex
	logs   []string
	traces int
}

func (c *collector) Export(_ context.Context, r *collogs.ExportLogsServiceRequest) (*collogs.ExportLogsServiceResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, rl := range r.ResourceLogs {
		for _, sl := range rl.ScopeLogs {
			for _, rec := range sl.LogRecords {
				c.logs = append(c.logs, rec.Body.GetStringValue())
			}
		}
	}
	return &collogs.ExportLogsServiceResponse{}, nil
}

type traceSink struct {
	coltrace.UnimplementedTraceServiceServer
	c *collector
}

func (s traceSink) Export(context.Context, *coltrace.ExportTraceServiceRequest) (*coltrace.ExportTraceServiceResponse, error) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	s.c.traces++
	return &coltrace.ExportTraceServiceResponse{}, nil
}

type metricSink struct {
	colmetrics.UnimplementedMetricsServiceServer
}

func (metricSink) Export(context.Context, *colmetrics.ExportMetricsServiceRequest) (*colmetrics.ExportMetricsServiceResponse, error) {
	return &colmetrics.ExportMetricsServiceResponse{}, nil
}

func startCollector(t *testing.T) (*collector, string) {
	t.Helper()
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := &collector{}
	srv := grpc.NewServer()
	collogs.RegisterLogsServiceServer(srv, c)
	coltrace.RegisterTraceServiceServer(srv, traceSink{c: c})
	colmetrics.RegisterMetricsServiceServer(srv, metricSink{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return c, lis.Addr().String()
}

// Mimir injects a URL, the compose setup uses host:port: both must reach the collector.
func TestExportsTracesAndLogs(t *testing.T) {
	for name, prefix := range map[string]string{"host and port": "", "URL": "http://"} {
		t.Run(name, func(t *testing.T) {
			c, addr := startCollector(t)
			shutdown, err := Setup(t.Context(), prefix+addr, "test")
			if err != nil {
				t.Fatal(err)
			}
			var stdout bytes.Buffer
			log := NewLogger(&stdout, "info")
			ctx, span := otel.Tracer("test").Start(t.Context(), "op")
			log.InfoContext(ctx, "kept")
			log.DebugContext(ctx, "below the level")
			span.End()

			flush, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
			defer cancel()
			if err := shutdown(flush); err != nil {
				t.Fatal(err)
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			if len(c.logs) != 1 || c.logs[0] != "kept" {
				t.Errorf("exported logs = %q, want only \"kept\"", c.logs)
			}
			if c.traces == 0 {
				t.Error("no traces exported")
			}
			if out := stdout.String(); !strings.Contains(out, `"trace_id"`) || strings.Contains(out, "below the level") {
				t.Errorf("unexpected stdout log: %s", out)
			}
		})
	}
}

func TestSetupRejectsInvalidEndpoint(t *testing.T) {
	for _, endpoint := range []string{"ftp://collector:4317", "http://"} {
		if _, err := Setup(t.Context(), endpoint, "test"); err == nil {
			t.Errorf("Setup(%q) succeeded, want an error", endpoint)
		}
	}
}

func TestLoggerWorksWithoutCollector(t *testing.T) {
	var stdout bytes.Buffer
	NewLogger(&stdout, "info").With(slog.String("k", "v")).Info("hello")
	if !strings.Contains(stdout.String(), `"k":"v"`) {
		t.Errorf("unexpected stdout log: %s", stdout.String())
	}
}
