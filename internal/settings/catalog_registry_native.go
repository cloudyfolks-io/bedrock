package settings

import (
	"fmt"
	"net/url"
	"time"
)

func registryNativeDefinitions() []Definition {
	return []Definition{
		{"registry-native.enabled", "false", "Initial state of the registry-native addon. Change the Addon object after install.", boolean},
		{"registry-native.host", "", "DNS name of the native registry. The addon waits until it is set.", domainName},
		{"registry-native.replicas", "2", "Replicas of the registry, the token service and the pull-through cache, from 1 to 5.", intBetween(minRegistryReplicas, maxRegistryReplicas)},
		{"registry-native.bucket", "bedrock-oci-registry", "Name of the bucket that holds the image blobs of the native registry.", bucketNameValue},
		{"registry-native.cache-upstream", "", "https URL of the one upstream registry that the pull-through cache mirrors, for example https://registry-1.docker.io. Empty means no cache: use it for a cluster without upstream access.", upstreamURL},
		{"registry-native.cache-host", "", "DNS name of the pull-through cache. Empty keeps the cache inside the cluster.", domainName},
		{"registry-native.cache-ttl", "168h", "Time after which the cache drops a cached image, at least 1h. Images in the registry itself are never dropped.", duration(time.Hour)},
	}
}

func upstreamURL(v string) error {
	if v == "" {
		return nil
	}
	parsed, err := url.Parse(v)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return fmt.Errorf("value %q is not an https URL of a registry without a path, a query or credentials", v)
	}
	return nil
}
