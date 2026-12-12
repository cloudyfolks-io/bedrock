package main

import (
	"bytes"
	"encoding/json"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/serializer/protobuf"
)

func TestObserveExactConfigMap(t *testing.T) {
	marker := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: markerName, Namespace: "default", UID: "the-api-marker-uid"},
		Data:       map[string]string{"state": "before-handoff"},
	}
	var value bytes.Buffer
	if err := protobuf.NewSerializer(nil, nil).Encode(marker, &value); err != nil {
		t.Fatal(err)
	}
	rangeJSON := func(key string, stored []byte, mod int64, extra bool) []byte {
		t.Helper()
		kv := map[string]any{"key": []byte(key), "value": stored, "create_revision": int64(9007199254740993),
			"mod_revision": mod, "version": 1}
		kvs := []any{kv}
		if extra {
			kvs = append(kvs, kv)
		}
		raw, err := json.Marshal(map[string]any{
			"header": map[string]any{"cluster_id": uint64(0xfedcba9876543210), "member_id": uint64(0x0123456789abcdef),
				"revision": int64(9007199254740995), "raft_term": 4},
			"kvs": kvs, "count": len(kvs),
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	got, err := observe(rangeJSON(markerKey, value.Bytes(), 9007199254740993, false))
	if err != nil || got["uid"] != marker.UID || got["mod_revision"] != "9007199254740993" ||
		got["cluster_id"] != "fedcba9876543210" || got["member_id"] != "0123456789abcdef" {
		t.Fatalf("got %v, %v", got, err)
	}

	marker.Data["state"] = "wrong"
	var wrong bytes.Buffer
	if err := protobuf.NewSerializer(nil, nil).Encode(marker, &wrong); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		raw  []byte
	}{
		{"wrong prefix", rangeJSON("/registry/configmaps/default/"+markerName, value.Bytes(), 9007199254740993, false)},
		{"encrypted payload", rangeJSON(markerKey, []byte("k8s:enc:aesgcm:v1:key1:opaque"), 9007199254740993, false)},
		{"wrong ConfigMap", rangeJSON(markerKey, wrong.Bytes(), 9007199254740993, false)},
		{"updated ConfigMap", rangeJSON(markerKey, value.Bytes(), 9007199254740994, false)},
		{"multiple keys", rangeJSON(markerKey, value.Bytes(), 9007199254740993, true)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if record, err := observe(tt.raw); record != nil || err == nil {
				t.Fatalf("unexpected result: %v, %v", record, err)
			}
		})
	}
}
