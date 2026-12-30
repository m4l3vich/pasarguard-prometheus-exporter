package collector

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/pasarguard/pasarguard-exporter/internal/node"
	"github.com/pasarguard/pasarguard-exporter/internal/panel"
)

// accumKey uniquely identifies a (user, direction, node) accumulator.
type accumKey struct {
	Email     string
	Direction string // "upload" or "download"
	NodeID    int    // Panel node ID (each node's Xray resets independently)
}

// nodeResult is the outcome of polling a single node during one scrape.
type nodeResult struct {
	node  panel.Node
	stats []node.UserStat
	err   error
}

// maxConcurrentNodes limits the number of nodes polled in parallel.
const maxConcurrentNodes = 16

var (
	downBytesDesc      = prometheus.NewDesc("down_bytes_total", "Bytes sent to the peer", []string{"email"}, nil)
	upBytesDesc        = prometheus.NewDesc("up_bytes_total", "Bytes received from the peer", []string{"email"}, nil)
	isOnlineDesc       = prometheus.NewDesc("is_online", "Is the peer online", []string{"email"}, nil)
	scrapeUpDesc       = prometheus.NewDesc("pasarguard_up", "Whether the last scrape was successful", nil, nil)
	scrapeDurationDesc = prometheus.NewDesc("pasarguard_scrape_duration_seconds", "Duration of the last scrape in seconds", nil, nil)

	nodeLabels        = []string{"node_id", "node"}
	nodeUpDesc        = prometheus.NewDesc("pasarguard_node_up", "Whether the node is connected in the Panel and answered the stats request", nodeLabels, nil)
	nodeDownBytesDesc = prometheus.NewDesc("pasarguard_node_user_down_bytes_total", "Bytes sent to the peer through the node", []string{"email", "node_id", "node"}, nil)
	nodeUpBytesDesc   = prometheus.NewDesc("pasarguard_node_user_up_bytes_total", "Bytes received from the peer through the node", []string{"email", "node_id", "node"}, nil)
)

// Collector implements prometheus.Collector for PasarGuard metrics.
// It queries Panel and Node APIs on every Prometheus scrape, handles
// the Xray counter reset problem with an in-memory accumulator, and
// emits the correct metric types.
type Collector struct {
	panelClient     *panel.Client
	nodeClient      *node.Client
	onlineThreshold time.Duration
	scrapeTimeout   time.Duration
	nodeTimeout     time.Duration

	// mu serializes scrapes: applying node results out of order would look
	// like a counter reset and count traffic twice.
	mu           sync.Mutex
	accumulators map[accumKey]int64 // monotonically increasing totals
	lastSeen     map[accumKey]int64 // last raw value from Xray
}

// NewCollector creates a new Collector.
func NewCollector(panelClient *panel.Client, nodeClient *node.Client, onlineThreshold, scrapeTimeout, nodeTimeout time.Duration) *Collector {
	return &Collector{
		panelClient:     panelClient,
		nodeClient:      nodeClient,
		onlineThreshold: onlineThreshold,
		scrapeTimeout:   scrapeTimeout,
		nodeTimeout:     nodeTimeout,
		accumulators:    make(map[accumKey]int64),
		lastSeen:        make(map[accumKey]int64),
	}
}

// Describe sends metric descriptors to the channel.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	ch <- downBytesDesc
	ch <- upBytesDesc
	ch <- isOnlineDesc
	ch <- scrapeUpDesc
	ch <- scrapeDurationDesc
	ch <- nodeUpDesc
	ch <- nodeDownBytesDesc
	ch <- nodeUpBytesDesc
}

// Collect performs a synchronous scrape: queries Panel for users/nodes,
// queries each node for traffic stats, updates accumulators, and emits metrics.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	defer c.mu.Unlock()

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), c.scrapeTimeout)
	defer cancel()

	// 1. Get user list from Panel (authoritative source of usernames + online status).
	users, err := c.panelClient.GetUsers(ctx)
	if err != nil {
		slog.Error("failed to get users from panel", "error", err)
		ch <- prometheus.MustNewConstMetric(scrapeUpDesc, prometheus.GaugeValue, 0)
		ch <- prometheus.MustNewConstMetric(scrapeDurationDesc, prometheus.GaugeValue, time.Since(start).Seconds())
		return
	}

	// 2. Get node list from Panel.
	nodes, err := c.panelClient.GetNodes(ctx)
	if err != nil {
		slog.Error("failed to get nodes from panel", "error", err)
		ch <- prometheus.MustNewConstMetric(scrapeUpDesc, prometheus.GaugeValue, 0)
		ch <- prometheus.MustNewConstMetric(scrapeDurationDesc, prometheus.GaugeValue, time.Since(start).Seconds())
		return
	}

	slog.Debug("scrape context", "users", len(users), "nodes", len(nodes))

	// 3. Poll nodes in parallel. Disabled nodes are ignored.
	results := c.pollNodes(ctx, nodes)

	// 4. Update accumulators from the nodes that answered.
	for _, r := range results {
		up := 1.0
		if r.node.Status != "connected" || r.err != nil {
			up = 0
		}
		ch <- prometheus.MustNewConstMetric(nodeUpDesc, prometheus.GaugeValue, up, strconv.Itoa(r.node.ID), r.node.Name)

		for _, s := range r.stats {
			c.updateAccum(accumKey{Email: s.Email, Direction: "upload", NodeID: r.node.ID}, s.Upload)
			c.updateAccum(accumKey{Email: s.Email, Direction: "download", NodeID: r.node.ID}, s.Download)
		}
	}

	// Totals include every accumulator, not only the ones refreshed in this
	// scrape, so an unreachable node does not make the counters go backwards.
	type emailTotals struct{ upload, download int64 }
	totals := make(map[string]*emailTotals)
	for key, value := range c.accumulators {
		et := totals[key.Email]
		if et == nil {
			et = &emailTotals{}
			totals[key.Email] = et
		}
		if key.Direction == "upload" {
			et.upload += value
		} else {
			et.download += value
		}
	}

	// 5. Emit metrics for each user from Panel (Panel is authoritative source).
	for _, u := range users {
		email := u.Username

		var uploadTotal int64
		if et, ok := totals[email]; ok {
			uploadTotal = et.upload
		}
		ch <- prometheus.MustNewConstMetric(upBytesDesc, prometheus.CounterValue, float64(uploadTotal), email)

		var downloadTotal int64
		if et, ok := totals[email]; ok {
			downloadTotal = et.download
		}
		ch <- prometheus.MustNewConstMetric(downBytesDesc, prometheus.CounterValue, float64(downloadTotal), email)

		isOnline := 0.0
		if u.OnlineAt != nil && time.Since(*u.OnlineAt) < c.onlineThreshold {
			isOnline = 1.0
		}
		ch <- prometheus.MustNewConstMetric(isOnlineDesc, prometheus.GaugeValue, isOnline, email)

		// Per-node series exist only for user/node pairs that have been seen.
		for _, r := range results {
			id := strconv.Itoa(r.node.ID)
			if v, ok := c.accumulators[accumKey{Email: email, Direction: "upload", NodeID: r.node.ID}]; ok {
				ch <- prometheus.MustNewConstMetric(nodeUpBytesDesc, prometheus.CounterValue, float64(v), email, id, r.node.Name)
			}
			if v, ok := c.accumulators[accumKey{Email: email, Direction: "download", NodeID: r.node.ID}]; ok {
				ch <- prometheus.MustNewConstMetric(nodeDownBytesDesc, prometheus.CounterValue, float64(v), email, id, r.node.Name)
			}
		}
	}

	ch <- prometheus.MustNewConstMetric(scrapeUpDesc, prometheus.GaugeValue, 1)
	ch <- prometheus.MustNewConstMetric(scrapeDurationDesc, prometheus.GaugeValue, time.Since(start).Seconds())
}

// pollNodes queries every non-disabled node with bounded concurrency. Nodes that
// are not connected are returned without being queried.
func (c *Collector) pollNodes(ctx context.Context, nodes []panel.Node) []nodeResult {
	results := make([]nodeResult, 0, len(nodes))
	for _, n := range nodes {
		if n.Status != "disabled" {
			results = append(results, nodeResult{node: n})
		}
	}

	var wg sync.WaitGroup
	sem := make(chan struct{}, maxConcurrentNodes)
	for i := range results {
		r := &results[i]
		if r.node.Status != "connected" {
			slog.Debug("skipping node", "node", r.node.Name, "status", r.node.Status)
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			nodeCtx, cancel := context.WithTimeout(ctx, c.nodeTimeout)
			defer cancel()

			endpoint := node.NodeEndpoint{
				Address:  fmt.Sprintf("%s:%d", r.node.Address, r.node.Port),
				APIKey:   r.node.APIKey,
				ServerCA: r.node.ServerCA,
			}
			r.stats, r.err = c.nodeClient.GetStats(nodeCtx, endpoint)
			if r.err != nil {
				slog.Warn("failed to get stats from node", "node", r.node.Name, "addr", endpoint.Address, "error", r.err)
				return
			}
			slog.Debug("node stats", "node", r.node.Name, "addr", endpoint.Address, "stats_count", len(r.stats))
			for _, s := range r.stats {
				slog.Debug("node stat entry", "node", r.node.Name, "email", s.Email, "upload", s.Upload, "download", s.Download)
			}
		}()
	}
	wg.Wait()
	return results
}

// updateAccum updates the accumulator for a key given a new raw value from Xray.
// MUST be called with c.mu held.
//
// Handles the Xray counter reset problem:
//   - Panel periodically reads nodes with reset=true, zeroing Xray counters
//   - Our exporter reads with reset=false, observing raw values
//   - When rawValue < lastSeen, a Panel reset occurred
//   - rawValue after a reset represents new traffic since the reset
//   - We add it to our accumulator so accumulators are monotonically increasing
func (c *Collector) updateAccum(key accumKey, rawValue int64) {
	prev, exists := c.lastSeen[key]
	if !exists {
		// First time seeing this key — initialize.
		c.accumulators[key] = rawValue
		c.lastSeen[key] = rawValue
		return
	}

	if rawValue >= prev {
		// Normal case: Xray counter grew — add the delta.
		delta := rawValue - prev
		c.accumulators[key] += delta
	} else {
		// rawValue < prev: Panel reset Xray counters.
		// rawValue is the new accumulation since the reset.
		c.accumulators[key] += rawValue
	}
	c.lastSeen[key] = rawValue
}
