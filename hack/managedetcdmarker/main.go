// managed-etcd-marker projects one exact etcdctl range response for the
// protected fresh smoke fixture. It never outputs the stored protobuf.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

const (
	markerName = "bedrock-etcd-continuity"
	markerKey  = "/etcd-source/configmaps/default/" + markerName
	inputLimit = 64 * 1024
)

func observe(raw []byte) (map[string]any, error) {
	var response struct {
		Header struct {
			ClusterID uint64 `json:"cluster_id"`
			MemberID  uint64 `json:"member_id"`
			RaftTerm  uint64 `json:"raft_term"`
			Revision  int64  `json:"revision"`
		} `json:"header"`
		KVs []struct {
			Key            []byte `json:"key"`
			Value          []byte `json:"value"`
			CreateRevision int64  `json:"create_revision"`
			ModRevision    int64  `json:"mod_revision"`
			Version        int64  `json:"version"`
			Lease          int64  `json:"lease"`
		} `json:"kvs"`
		Count int64 `json:"count"`
		More  bool  `json:"more"`
	}
	// Count is optional when not requested; the exact returned KV is required.
	if err := json.Unmarshal(raw, &response); err != nil || len(response.KVs) != 1 ||
		response.Count < 0 || response.Count > 1 || response.More {
		return nil, errors.New("expected one exact etcd key")
	}
	header, kv := response.Header, response.KVs[0]
	if string(kv.Key) != markerKey || kv.ModRevision <= 0 || kv.ModRevision != kv.CreateRevision ||
		kv.Version != 1 || kv.Lease != 0 || header.Revision < kv.ModRevision ||
		header.ClusterID == 0 || header.MemberID == 0 || header.RaftTerm == 0 {
		return nil, errors.New("etcd key does not identify a newly created marker")
	}

	// Kubernetes 1.36 stores ConfigMap values as a k8s envelope and clears
	// resourceVersion on writes. The API sets it from the etcd mod_revision.
	// Reject encrypted or alternate encodings; this probe never reads keys.
	body, ok := bytes.CutPrefix(kv.Value, []byte("k8s\x00"))
	var envelope runtime.Unknown
	if !ok || envelope.Unmarshal(body) != nil || envelope.APIVersion != "v1" || envelope.Kind != "ConfigMap" ||
		envelope.ContentEncoding != "" || envelope.ContentType != "" {
		return nil, errors.New("etcd value is not a plaintext Kubernetes v1 ConfigMap")
	}
	var marker corev1.ConfigMap
	if marker.Unmarshal(envelope.Raw) != nil || marker.Namespace != "default" || marker.Name != markerName ||
		marker.UID == "" || marker.ResourceVersion != "" || marker.DeletionTimestamp != nil ||
		len(marker.BinaryData) != 0 || len(marker.Data) != 1 || marker.Data["state"] != "before-handoff" {
		return nil, errors.New("stored ConfigMap differs from the fixture marker")
	}
	return map[string]any{
		"key": string(kv.Key), "value_sha256": fmt.Sprintf("%x", sha256.Sum256(kv.Value)),
		"namespace": marker.Namespace, "name": marker.Name, "uid": marker.UID, "state": marker.Data["state"],
		"create_revision": strconv.FormatInt(kv.CreateRevision, 10), "mod_revision": strconv.FormatInt(kv.ModRevision, 10),
		"version": kv.Version, "header_revision": strconv.FormatInt(header.Revision, 10),
		"raft_term": strconv.FormatUint(header.RaftTerm, 10), "cluster_id": fmt.Sprintf("%016x", header.ClusterID),
		"member_id": fmt.Sprintf("%016x", header.MemberID),
	}, nil
}

func main() {
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, inputLimit+1))
	if err == nil && len(raw) <= inputLimit {
		var record map[string]any
		record, err = observe(raw)
		if err == nil {
			err = json.NewEncoder(os.Stdout).Encode(record)
		}
	} else {
		err = errors.New("invalid etcd marker input size")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
