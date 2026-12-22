package testenv

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	registry    = "/registry/"
	registryEnd = "/registry0"
	// etcd refuses a transaction with more than 128 operations.
	transactionSize = 100
)

// store changes the etcd of a control plane directly. The API server sees such a change the way it sees
// one of another API server, so finalizers, admission and namespaces that never finish do not get in the way.
type store struct {
	url    string
	client *http.Client
}

type record struct {
	revision int64
	value    string
}

type operation struct {
	Put    *putRequest    `json:"requestPut,omitempty"`
	Delete *deleteRequest `json:"requestDeleteRange,omitempty"`
}

type putRequest struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type deleteRequest struct {
	Key string `json:"key"`
}

func newStore(address *url.URL) store {
	return store{url: address.String(), client: &http.Client{Timeout: 30 * time.Second}}
}

func encode(key string) string { return base64.StdEncoding.EncodeToString([]byte(key)) }

func putKey(key, value string) operation {
	return operation{Put: &putRequest{Key: encode(key), Value: value}}
}

func deleteKey(key string) operation {
	return operation{Delete: &deleteRequest{Key: encode(key)}}
}

func (s store) records(keysOnly bool) (map[string]record, error) {
	var out struct {
		KVs []struct {
			Key         string `json:"key"`
			ModRevision string `json:"mod_revision"`
			Value       string `json:"value"`
		} `json:"kvs"`
	}
	in := map[string]any{"key": encode(registry), "range_end": encode(registryEnd), "keys_only": keysOnly}
	if err := s.call("/v3/kv/range", in, &out); err != nil {
		return nil, err
	}
	records := make(map[string]record, len(out.KVs))
	for _, kv := range out.KVs {
		key, err := base64.StdEncoding.DecodeString(kv.Key)
		if err != nil {
			return nil, err
		}
		revision, err := strconv.ParseInt(kv.ModRevision, 10, 64)
		if err != nil {
			return nil, err
		}
		records[string(key)] = record{revision: revision, value: kv.Value}
	}
	return records, nil
}

func (s store) apply(operations []operation) error {
	for len(operations) > 0 {
		size := min(len(operations), transactionSize)
		var out struct {
			Succeeded bool `json:"succeeded"`
		}
		if err := s.call("/v3/kv/txn", map[string]any{"success": operations[:size]}, &out); err != nil {
			return err
		}
		if !out.Succeeded {
			return fmt.Errorf("etcd did not apply %d operations", size)
		}
		operations = operations[size:]
	}
	return nil
}

func (s store) call(path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	resp, err := s.client.Post(s.url+path, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("etcd %s: %s: %s", path, resp.Status, message)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
