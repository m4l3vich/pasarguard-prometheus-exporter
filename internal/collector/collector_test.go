package collector

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"

	"github.com/pasarguard/pasarguard-exporter/internal/node"
	statpb "github.com/pasarguard/pasarguard-exporter/internal/node/proto"
	"github.com/pasarguard/pasarguard-exporter/internal/panel"
)

type fakeNode struct {
	statpb.UnimplementedNodeServiceServer
	value atomic.Int64
	fail  atomic.Bool
	hang  atomic.Bool
}

func (f *fakeNode) GetStats(ctx context.Context, _ *statpb.StatRequest) (*statpb.StatResponse, error) {
	if f.hang.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if f.fail.Load() {
		return nil, context.Canceled
	}
	return &statpb.StatResponse{Stats: []*statpb.Stat{
		{Name: "1.alice", Type: "downlink", Value: f.value.Load()},
	}}, nil
}

func startNode(t *testing.T, value int64) (*fakeNode, int) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeNode{}
	f.value.Store(value)
	s := grpc.NewServer()
	statpb.RegisterNodeServiceServer(s, f)
	go func() { _ = s.Serve(lis) }()
	t.Cleanup(s.Stop)
	return f, lis.Addr().(*net.TCPAddr).Port
}

// gather returns metric values keyed by "name" or "name/node".
func gather(t *testing.T, reg *prometheus.Registry) map[string]float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, mf := range families {
		for _, m := range mf.GetMetric() {
			key := mf.GetName()
			for _, l := range m.GetLabel() {
				if l.GetName() == "node" {
					key += "/" + l.GetValue()
				}
			}
			out[key] = m.GetCounter().GetValue() + m.GetGauge().GetValue()
		}
	}
	return out
}

func TestPerNodeMetricsAndFailures(t *testing.T) {
	// Both nodes share an address and differ only by port.
	a, portA := startNode(t, 100)
	b, portB := startNode(t, 1000)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body any
		if r.URL.Path == "/api/users" {
			body = map[string]any{"total": 1, "users": []panel.User{{Username: "alice"}}}
		} else {
			body = map[string]any{"total": 3, "nodes": []panel.Node{
				{ID: 1, Name: "a", Address: "127.0.0.1", Port: portA, Status: "connected"},
				{ID: 2, Name: "b", Address: "127.0.0.1", Port: portB, Status: "connected"},
				{ID: 3, Name: "off", Address: "127.0.0.1", Port: 1, Status: "disabled"},
			}}
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer srv.Close()

	reg := prometheus.NewRegistry()
	reg.MustRegister(NewCollector(
		panel.NewClient(srv.URL, panel.Credentials{APIKey: "k"}, nil),
		node.NewClient(nil), time.Minute, 5*time.Second, 300*time.Millisecond))

	check := func(step string, want map[string]float64) {
		t.Helper()
		got := gather(t, reg)
		for k, v := range want {
			if actual, ok := got[k]; !ok || actual != v {
				t.Errorf("%s: %s = %v (present=%v), want %v", step, k, actual, ok, v)
			}
		}
		if _, ok := got["pasarguard_node_up/off"]; ok {
			t.Errorf("%s: disabled node must not be reported", step)
		}
	}

	check("initial", map[string]float64{
		"down_bytes_total":                        1100,
		"pasarguard_node_user_down_bytes_total/a": 100,
		"pasarguard_node_user_down_bytes_total/b": 1000,
		"pasarguard_node_up/a":                    1,
		"pasarguard_node_up/b":                    1,
	})

	a.value.Store(150)
	b.fail.Store(true)
	check("node error", map[string]float64{
		"down_bytes_total":                        1150,
		"pasarguard_node_user_down_bytes_total/b": 1000,
		"pasarguard_node_up/b":                    0,
		"pasarguard_up":                           1,
	})

	b.fail.Store(false)
	b.hang.Store(true)
	check("node timeout", map[string]float64{
		"down_bytes_total":     1150,
		"pasarguard_node_up/a": 1,
		"pasarguard_node_up/b": 0,
	})

	b.hang.Store(false)
	b.value.Store(1010)
	a.value.Store(20) // Xray counter reset
	check("recovery and reset", map[string]float64{
		"down_bytes_total":                        1180,
		"pasarguard_node_user_down_bytes_total/a": 170,
		"pasarguard_node_user_down_bytes_total/b": 1010,
		"pasarguard_node_up/b":                    1,
	})
}
