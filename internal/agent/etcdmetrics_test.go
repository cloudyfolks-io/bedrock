package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const etcdMetricsSample = `# HELP etcd_server_has_leader Whether or not a leader exists. 1 is existence, 0 is not.
# TYPE etcd_server_has_leader gauge
etcd_server_has_leader 1
# HELP etcd_server_leader_changes_seen_total The number of leader changes seen.
# TYPE etcd_server_leader_changes_seen_total counter
etcd_server_leader_changes_seen_total 2
# HELP etcd_network_active_peers The current number of active peer connections.
# TYPE etcd_network_active_peers gauge
etcd_network_active_peers{Local="a",Remote="b"} 1
etcd_network_active_peers{Local="a",Remote="c"} 1
# HELP etcd_debugging_mvcc_keys_total Total number of keys.
# TYPE etcd_debugging_mvcc_keys_total gauge
etcd_debugging_mvcc_keys_total 4242
# HELP etcd_mvcc_db_total_size_in_bytes Total size of the underlying database physically allocated in bytes.
# TYPE etcd_mvcc_db_total_size_in_bytes gauge
etcd_mvcc_db_total_size_in_bytes 2.5e+07
go_goroutines 99
`

func TestFilterEtcdMetricsKeepsOnlyTheAlertSeries(t *testing.T) {
	got := filterEtcdMetrics([]byte(etcdMetricsSample))
	for _, want := range []string{"etcd_server_has_leader 1\n", "etcd_server_leader_changes_seen_total 2\n", `etcd_network_active_peers{Local="a",Remote="c"} 1`, "etcd_mvcc_db_total_size_in_bytes 2.5e+07\n", "# TYPE etcd_server_has_leader gauge\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"etcd_debugging_mvcc_keys_total", "go_goroutines"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("%s must be dropped:\n%s", unwanted, got)
		}
	}
}

func TestRunEtcdMetricsWritesTheTextfileOfAController(t *testing.T) {
	etcd := &fakeEtcd{metrics: etcdMetricsSample, extra: []string{"https://10.0.0.2:2379", "https://10.0.0.3:2379"}}
	srv := startEtcd(t, etcd)
	deps := defragDeps(t, srv, "n1", time.Now())
	if err := RunEtcdMetrics(context.Background(), deps); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(deps.Root, textfileDir, etcdMetricsTextfile))
	if err != nil {
		t.Fatal(err)
	}
	content := string(raw)
	for _, want := range []string{"etcd_server_has_leader 1\n", "bedrock_etcd_metrics_up 1\n", "bedrock_etcd_cluster_members 3\n"} {
		if !strings.Contains(content, want) {
			t.Errorf("missing %q in\n%s", want, content)
		}
	}
	etcd.metrics = ""
	if err := RunEtcdMetrics(context.Background(), deps); err == nil {
		t.Fatal("a failed read must be returned")
	}
	raw, _ = os.ReadFile(filepath.Join(deps.Root, textfileDir, etcdMetricsTextfile))
	if !strings.Contains(string(raw), "bedrock_etcd_metrics_up 0\n") || strings.Contains(string(raw), "etcd_server_has_leader") {
		t.Fatalf("a failed read must report up 0 and no stale series:\n%s", raw)
	}
}

func TestRunEtcdMetricsRemovesTheFileWithoutEtcd(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, textfileDir, etcdMetricsTextfile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("etcd_server_has_leader 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RunEtcdMetrics(context.Background(), Deps{Root: root}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a worker must not keep etcd series: %v", err)
	}
}
