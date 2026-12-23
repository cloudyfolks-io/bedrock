package agent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
)

var (
	etcdPKIDir          = hostpaths.Rel(hostpaths.PKIDir(hostpaths.K0sDataDir))
	etcdDefragStateFile = hostpaths.Rel(hostpaths.EtcdDefragState)
)

const (
	etcdDefaultEndpoint   = "https://127.0.0.1:2379"
	etcdClientCert        = "apiserver-etcd-client.crt"
	etcdClientKey         = "apiserver-etcd-client.key"
	etcdCA                = "etcd/ca.crt"
	minReclaimBytes       = 268435456
	defragSlotMinutes     = 15
	defragSlotCount       = 4
	defragStartHour       = 3
	defragRequestTimeout  = 10 * time.Minute
	etcdProbeTimeout      = 30 * time.Second
	etcdStatusPath        = "/v3/maintenance/status"
	etcdDefragmentPath    = "/v3/maintenance/defragment"
	etcdHealthPath        = "/health"
	etcdMemberListPath    = "/v3/cluster/member/list"
	etcdEmptyJSONObject   = "{}"
	etcdHealthyAnswerWord = "true"
)

type etcdStatus struct {
	DBSize      int64
	DBSizeInUse int64
}

func defragSlotStart(now time.Time, index int) time.Time {
	utc := now.UTC()
	sunday := time.Date(utc.Year(), utc.Month(), utc.Day()-int(utc.Weekday()), defragStartHour, 0, 0, 0, time.UTC)
	slot := sunday.Add(time.Duration(defragSlotMinutes*(index%defragSlotCount)) * time.Minute)
	if slot.After(utc) {
		return slot.AddDate(0, 0, -7)
	}
	return slot
}

func inDefragSlot(now time.Time, index int) bool {
	return now.UTC().Sub(defragSlotStart(now, index)) < defragSlotMinutes*time.Minute
}

func controllerIndex(hosts []platformv1.Host, node string) (int, bool) {
	names := make([]string, 0, len(hosts))
	for _, h := range hosts {
		if platformv1.HostHasRole(h, platformv1.RoleControlPlane) {
			names = append(names, h.Name)
		}
	}
	slices.Sort(names)
	index := slices.Index(names, node)
	return index, index >= 0
}

func defragWorthIt(status etcdStatus) bool {
	return status.DBSize-status.DBSizeInUse >= minReclaimBytes
}

func parseEtcdStatus(raw []byte) (etcdStatus, error) {
	var wire struct {
		DBSize      json.Number `json:"dbSize"`
		DBSizeInUse json.Number `json:"dbSizeInUse"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&wire); err != nil {
		return etcdStatus{}, err
	}
	size, err := sizeOf(wire.DBSize)
	if err != nil {
		return etcdStatus{}, fmt.Errorf("dbSize: %w", err)
	}
	inUse, err := sizeOf(wire.DBSizeInUse)
	if err != nil {
		return etcdStatus{}, fmt.Errorf("dbSizeInUse: %w", err)
	}
	return etcdStatus{DBSize: size, DBSizeInUse: inUse}, nil
}

func sizeOf(value json.Number) (int64, error) {
	if value == "" {
		return 0, nil
	}
	return strconv.ParseInt(string(value), 10, 64)
}

func etcdCall(ctx context.Context, c *http.Client, method, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, defragRequestTimeout)
	defer cancel()
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader(etcdEmptyJSONObject)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s %s: %s: %s", method, url, resp.Status, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

func etcdMemberHealth(ctx context.Context, c *http.Client, endpoint string) error {
	probe, cancel := context.WithTimeout(ctx, etcdProbeTimeout)
	defer cancel()
	raw, err := etcdCall(probe, c, http.MethodGet, endpoint+etcdHealthPath)
	if err != nil {
		return err
	}
	var answer struct {
		Health string `json:"health"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return err
	}
	if answer.Health != etcdHealthyAnswerWord {
		return fmt.Errorf("etcd member at %s is not healthy: %s", endpoint, strings.TrimSpace(string(raw)))
	}
	return nil
}

func etcdMemberEndpoints(ctx context.Context, c *http.Client, endpoint string) ([]string, error) {
	raw, err := etcdCall(ctx, c, http.MethodPost, endpoint+etcdMemberListPath)
	if err != nil {
		return nil, err
	}
	var list struct {
		Members []struct {
			Name       string   `json:"name"`
			ClientURLs []string `json:"clientURLs"`
		} `json:"members"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	endpoints := make([]string, 0, len(list.Members))
	for _, member := range list.Members {
		if len(member.ClientURLs) == 0 || member.ClientURLs[0] == "" {
			return nil, fmt.Errorf("etcd member %q has no client URL and is not healthy", member.Name)
		}
		endpoints = append(endpoints, member.ClientURLs[0])
	}
	return endpoints, nil
}

func etcdAllMembersHealthy(ctx context.Context, c *http.Client, endpoint string) error {
	endpoints, err := etcdMemberEndpoints(ctx, c, endpoint)
	if err != nil {
		return err
	}
	for _, member := range endpoints {
		if err := etcdMemberHealth(ctx, c, member); err != nil {
			return fmt.Errorf("defrag skipped this week, a member is not healthy: %w", err)
		}
	}
	return nil
}

func defragMember(ctx context.Context, c *http.Client, endpoint string) (bool, error) {
	if err := etcdMemberHealth(ctx, c, endpoint); err != nil {
		return false, err
	}
	raw, err := etcdCall(ctx, c, http.MethodPost, endpoint+etcdStatusPath)
	if err != nil {
		return false, err
	}
	status, err := parseEtcdStatus(raw)
	if err != nil {
		return false, err
	}
	if !defragWorthIt(status) {
		return false, nil
	}
	if _, err := etcdCall(ctx, c, http.MethodPost, endpoint+etcdDefragmentPath); err != nil {
		return true, err
	}
	return true, etcdMemberHealth(ctx, c, endpoint)
}

func etcdHTTPClient(root string) (*http.Client, error) {
	dir := filepath.Join(root, etcdPKIDir)
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, etcdClientCert), filepath.Join(dir, etcdClientKey))
	if err != nil {
		return nil, err
	}
	caPEM, err := os.ReadFile(filepath.Join(dir, etcdCA))
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("no certificate in %s", etcdCA)
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{Certificates: []tls.Certificate{pair}, RootCAs: pool, MinVersion: tls.VersionTLS12}}}, nil
}

func readDefragStamp(root string) time.Time {
	raw, err := os.ReadFile(filepath.Join(root, etcdDefragStateFile))
	if err != nil {
		return time.Time{}
	}
	seconds, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(seconds, 0)
}

func writeDefragStamp(root string, at time.Time) error {
	path := filepath.Join(root, etcdDefragStateFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strconv.FormatInt(at.Unix(), 10)), 0o600)
}

func RunEtcdDefrag(ctx context.Context, c client.Client, deps Deps) error {
	var hosts platformv1.HostList
	if err := c.List(ctx, &hosts); err != nil {
		return err
	}
	index, ok := controllerIndex(hosts.Items, deps.Node)
	now := deps.Now()
	if !ok || !inDefragSlot(now, index) {
		return nil
	}
	slot := defragSlotStart(now, index)
	if !readDefragStamp(deps.Root).Before(slot) {
		return nil
	}
	if err := writeDefragStamp(deps.Root, slot); err != nil {
		return err
	}
	httpClient, err := etcdHTTPClient(deps.Root)
	if err != nil {
		return err
	}
	endpoint := cmp.Or(deps.EtcdEndpoint, etcdDefaultEndpoint)
	if err := etcdAllMembersHealthy(ctx, httpClient, endpoint); err != nil {
		return err
	}
	did, err := defragMember(ctx, httpClient, endpoint)
	if did && err == nil {
		logLine("etcd member defragmented")
	}
	return err
}
