package agent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

const etcdTransferLeadershipPath = "/v3/maintenance/transfer-leadership"

// handOffEtcdLeader moves the etcd leadership to another member when the
// local member leads, before the agent restarts the k0s controller of this
// host. Without it the restart costs an election, and with slow disks the
// write and ReadIndex stalls of the election made the kube-vip holder on
// another controller miss its lease renewal: the API VIP was gone for 18.8 s
// during the lab.30 to lab.31 upgrade of S1-C. Best effort: a failure is
// logged, and the restart goes on.
func handOffEtcdLeader(ctx context.Context, deps Deps) {
	c, err := etcdHTTPClient(deps.Root)
	if err != nil {
		return
	}
	moved, err := moveEtcdLeaderOff(ctx, c, cmp.Or(deps.EtcdEndpoint, etcdDefaultEndpoint))
	switch {
	case err != nil:
		fmt.Fprintf(os.Stderr, "agent: move the etcd leader before the k0s restart: %v\n", err)
	case moved != "":
		logLine("etcd leader moved to member " + moved + " before the k0s restart")
	}
}

// moveEtcdLeaderOff returns the member that took the leadership, or "" when
// the local member did not lead.
func moveEtcdLeaderOff(ctx context.Context, c *http.Client, endpoint string) (string, error) {
	raw, err := etcdCall(ctx, c, http.MethodPost, endpoint+etcdStatusPath)
	if err != nil {
		return "", err
	}
	var status struct {
		Header struct {
			MemberID string `json:"member_id"`
		} `json:"header"`
		Leader string `json:"leader"`
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		return "", err
	}
	if status.Leader == "" || status.Leader != status.Header.MemberID {
		return "", nil
	}
	raw, err = etcdCall(ctx, c, http.MethodPost, endpoint+etcdMemberListPath)
	if err != nil {
		return "", err
	}
	var list struct {
		Members []struct {
			ID         string   `json:"ID"`
			ClientURLs []string `json:"clientURLs"`
			IsLearner  bool     `json:"isLearner"`
		} `json:"members"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return "", err
	}
	for _, member := range list.Members {
		if member.ID == status.Leader || member.IsLearner || len(member.ClientURLs) == 0 {
			continue
		}
		if etcdMemberHealth(ctx, c, member.ClientURLs[0]) != nil {
			continue
		}
		body, _ := json.Marshal(map[string]string{"targetID": member.ID})
		if err := etcdPost(ctx, c, endpoint+etcdTransferLeadershipPath, body); err != nil {
			return "", err
		}
		return member.ID, nil
	}
	return "", fmt.Errorf("no healthy etcd member to take the leadership")
}

func etcdPost(ctx context.Context, c *http.Client, url string, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, defragRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("POST %s: %s: %s", url, resp.Status, strings.TrimSpace(string(raw)))
	}
	return nil
}
