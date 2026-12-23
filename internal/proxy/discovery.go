package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/http/httputil"
	"slices"
	"strconv"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
)

func listsGroups(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.TrimSuffix(r.URL.Path, "/") == "/apis"
}

// sortedGroups makes a proxy that puts the groups of Bedrock before all others
// but the RBAC group, whose roles share their name with the Role of Bedrock.
// For a name that several groups have, such as subnets, kubectl takes the first
// group of this list, and the API server sorts the groups of all CRDs by name.
func sortedGroups(proxy httputil.ReverseProxy) http.Handler {
	rewrite, modify := proxy.Rewrite, proxy.ModifyResponse
	proxy.Rewrite = func(pr *httputil.ProxyRequest) {
		rewrite(pr)
		// The transport then asks for gzip itself and unpacks the answer.
		pr.Out.Header.Del("Accept-Encoding")
		// The ETag of the API server stands for its own order.
		pr.Out.Header.Del("If-None-Match")
	}
	proxy.ModifyResponse = func(res *http.Response) error {
		if err := modify(res); err != nil {
			return err
		}
		return sortGroups(res)
	}
	return &proxy
}

func sortGroups(res *http.Response) error {
	mediaType, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" || res.StatusCode != http.StatusOK || res.Header.Get("Content-Encoding") != "" {
		return nil
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if err := res.Body.Close(); err != nil {
		return err
	}
	body = groupsSorted(body)
	res.Body = io.NopCloser(bytes.NewReader(body))
	res.ContentLength = int64(len(body))
	res.Header.Set("Content-Length", strconv.Itoa(len(body)))
	res.Header.Del("ETag")
	return nil
}

// groupsSorted returns an answer that it does not know as it is.
func groupsSorted(body []byte) []byte {
	var answer map[string]json.RawMessage
	if json.Unmarshal(body, &answer) != nil {
		return body
	}
	list := "groups"
	if _, aggregated := answer["items"]; aggregated {
		list = "items"
	}
	var groups []json.RawMessage
	if json.Unmarshal(answer[list], &groups) != nil {
		return body
	}
	slices.SortStableFunc(groups, func(a, b json.RawMessage) int { return rankOfGroup(a) - rankOfGroup(b) })
	sorted, err := json.Marshal(groups)
	if err != nil {
		return body
	}
	answer[list] = sorted
	out, err := json.Marshal(answer)
	if err != nil {
		return body
	}
	return out
}

func rankOfGroup(raw json.RawMessage) int {
	var group struct {
		Name     string `json:"name"`
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
	}
	if json.Unmarshal(raw, &group) != nil {
		return 2
	}
	switch name := group.Name + group.Metadata.Name; {
	case name == rbacv1.GroupName:
		return 0
	case bedrockapi.Serves(name):
		return 1
	}
	return 2
}
