package agent

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	etcdMetricsTextfile = "bedrock_etcd.prom"
	etcdMetricsPath     = "/metrics"
	etcdMetricsTimeout  = 20 * time.Second
)

// etcdMetricNames are the etcd series that the alerts need. etcd listens on
// 127.0.0.1 with client certificates only, so Prometheus cannot scrape it.
// The agent reads them on each controller and hands them to the node
// exporter through the textfile collector.
var etcdMetricNames = map[string]bool{
	"etcd_server_has_leader":                  true,
	"etcd_server_is_leader":                   true,
	"etcd_server_leader_changes_seen_total":   true,
	"etcd_server_proposals_failed_total":      true,
	"etcd_server_quota_backend_bytes":         true,
	"etcd_mvcc_db_total_size_in_bytes":        true,
	"etcd_mvcc_db_total_size_in_use_in_bytes": true,
	"etcd_network_active_peers":               true,
}

func metricName(line string) string {
	end := strings.IndexAny(line, "{ ")
	if end < 0 {
		return line
	}
	return line[:end]
}

// filterEtcdMetrics keeps the wanted series with their HELP and TYPE lines.
func filterEtcdMetrics(raw []byte) string {
	var out strings.Builder
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		name := metricName(line)
		if fields := strings.Fields(line); len(fields) >= 3 && fields[0] == "#" && (fields[1] == "HELP" || fields[1] == "TYPE") {
			name = fields[2]
		}
		if etcdMetricNames[name] {
			out.WriteString(line)
			out.WriteByte('\n')
		}
	}
	return out.String()
}

func etcdMetricsContent(filtered string, members int, up bool) string {
	value := 0
	if up {
		value = 1
	}
	return fmt.Sprintf("%s# HELP bedrock_etcd_metrics_up 1 when the agent read the metrics of the local etcd member.\n# TYPE bedrock_etcd_metrics_up gauge\nbedrock_etcd_metrics_up %d\n# HELP bedrock_etcd_cluster_members Members in the etcd member list.\n# TYPE bedrock_etcd_cluster_members gauge\nbedrock_etcd_cluster_members %d\n", filtered, value, members)
}

// RunEtcdMetrics writes the etcd series of the local member for the node
// exporter. A host without etcd writes no file.
func RunEtcdMetrics(ctx context.Context, deps Deps) error {
	path := filepath.Join(deps.Root, textfileDir, etcdMetricsTextfile)
	if !hasEtcd(deps.Root) {
		return removeIfExists(path)
	}
	ctx, cancel := context.WithTimeout(ctx, etcdMetricsTimeout)
	defer cancel()
	endpoint := cmp.Or(deps.EtcdEndpoint, etcdDefaultEndpoint)
	filtered, members, readErr := readEtcdMetrics(ctx, deps.Root, endpoint)
	if err := writeTextfile(deps.Root, etcdMetricsTextfile, etcdMetricsContent(filtered, members, readErr == nil)); err != nil {
		return err
	}
	return readErr
}

func readEtcdMetrics(ctx context.Context, root, endpoint string) (string, int, error) {
	httpClient, err := etcdHTTPClient(root)
	if err != nil {
		return "", 0, err
	}
	raw, err := etcdCall(ctx, httpClient, http.MethodGet, endpoint+etcdMetricsPath)
	if err != nil {
		return "", 0, err
	}
	members, err := etcdMemberEndpoints(ctx, httpClient, endpoint)
	if err != nil {
		return filterEtcdMetrics(raw), 0, err
	}
	return filterEtcdMetrics(raw), len(members), nil
}

func writeTextfile(root, name, content string) error {
	dir := filepath.Join(root, textfileDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	temp := filepath.Join(dir, "."+name+".tmp")
	if err := os.WriteFile(temp, []byte(content), 0o644); err != nil {
		return err
	}
	return os.Rename(temp, filepath.Join(dir, name))
}
