package network

import (
	"slices"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
)

const peeringRange = "169.254.0.0/16"

func peeringOf(name string, age int, a, b, spec, status string) networkv1.NetworkPeering {
	return networkv1.NetworkPeering{
		ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name), CreationTimestamp: metav1.NewTime(time.Unix(int64(1000+age), 0))},
		Spec:       networkv1.NetworkPeeringSpec{NetworkRefs: []string{a, b}, ConnectCIDR: spec},
		Status:     networkv1.NetworkPeeringStatus{ConnectCIDR: status},
	}
}

func TestResolvePeeringAllocatesTheLowestFreeSlash30(t *testing.T) {
	self := peeringOf("a-b", 1, "a", "b", "", "")
	cidr, violation := ResolvePeering(self, []networkv1.NetworkPeering{self}, peeringRange)
	if violation != nil || cidr != "169.254.0.0/30" {
		t.Fatalf("cidr %q violation %+v", cidr, violation)
	}
}

func TestResolvePeeringSkipsEveryHeldSlash30(t *testing.T) {
	self := peeringOf("c-d", 9, "c", "d", "", "")
	all := []networkv1.NetworkPeering{
		self,
		peeringOf("a-b", 1, "a", "b", "", "169.254.0.0/30"),
		peeringOf("a-c", 2, "a", "c", "169.254.0.4/30", ""),
		peeringOf("a-d", 3, "a", "d", "", "169.254.0.12/30"),
	}
	cidr, violation := ResolvePeering(self, all, peeringRange)
	if violation != nil || cidr != "169.254.0.8/30" {
		t.Fatalf("cidr %q violation %+v", cidr, violation)
	}
}

func TestResolvePeeringKeepsTheRecordedSlash30(t *testing.T) {
	self := peeringOf("c-d", 9, "c", "d", "", "169.254.0.40/30")
	all := []networkv1.NetworkPeering{peeringOf("a-b", 1, "a", "b", "", "169.254.0.0/30"), self}
	cidr, violation := ResolvePeering(self, all, peeringRange)
	if violation != nil || cidr != "169.254.0.40/30" {
		t.Fatalf("cidr %q violation %+v", cidr, violation)
	}
}

func TestResolvePeeringIgnoresPeeringsThatAreBeingDeleted(t *testing.T) {
	self := peeringOf("c-d", 9, "c", "d", "", "")
	gone := peeringOf("a-b", 1, "a", "b", "", "169.254.0.0/30")
	gone.DeletionTimestamp = ptrTime(time.Unix(2000, 0))
	cidr, _ := ResolvePeering(self, []networkv1.NetworkPeering{gone, self}, peeringRange)
	if cidr != "169.254.0.0/30" {
		t.Fatalf("cidr %q", cidr)
	}
}

func ptrTime(t time.Time) *metav1.Time {
	value := metav1.NewTime(t)
	return &value
}

func TestResolvePeeringTakesTheConnectCIDROfTheSpec(t *testing.T) {
	self := peeringOf("a-b", 1, "a", "b", "10.9.0.0/30", "")
	cidr, violation := ResolvePeering(self, []networkv1.NetworkPeering{self}, peeringRange)
	if violation != nil || cidr != "10.9.0.0/30" {
		t.Fatalf("cidr %q violation %+v", cidr, violation)
	}
}

func TestResolvePeeringRefusesAConnectCIDRThatAnOlderPeeringHolds(t *testing.T) {
	older := peeringOf("a-b", 1, "a", "b", "10.9.0.0/30", "10.9.0.0/30")
	self := peeringOf("a-c", 2, "a", "c", "10.9.0.0/30", "")
	cidr, violation := ResolvePeering(self, []networkv1.NetworkPeering{older, self}, peeringRange)
	if cidr != "" || violation == nil || violation.Reason != ReasonConnectCIDRInUse {
		t.Fatalf("cidr %q violation %+v", cidr, violation)
	}
	if cidr, violation = ResolvePeering(older, []networkv1.NetworkPeering{older, self}, peeringRange); violation != nil || cidr != "10.9.0.0/30" {
		t.Fatalf("the older peering keeps it: %q %+v", cidr, violation)
	}
}

func TestResolvePeeringRefusesAConnectCIDRThatARecordedPeeringHolds(t *testing.T) {
	recorded := peeringOf("a-b", 5, "a", "b", "", "169.254.0.0/30")
	self := peeringOf("a-c", 1, "a", "c", "169.254.0.0/30", "")
	_, violation := ResolvePeering(self, []networkv1.NetworkPeering{recorded, self}, peeringRange)
	if violation == nil || violation.Reason != ReasonConnectCIDRInUse {
		t.Fatalf("violation %+v", violation)
	}
}

func TestResolvePeeringReportsAFullRange(t *testing.T) {
	self := peeringOf("a-c", 2, "a", "c", "", "")
	all := []networkv1.NetworkPeering{peeringOf("a-b", 1, "a", "b", "", "169.254.0.0/30"), self}
	cidr, violation := ResolvePeering(self, all, "169.254.0.0/30")
	if cidr != "" || violation == nil || violation.Reason != ReasonConnectCIDRInUse {
		t.Fatalf("cidr %q violation %+v", cidr, violation)
	}
}

func TestResolvePeeringRefusesASecondPeeringOfTheSamePair(t *testing.T) {
	older := peeringOf("a-b", 1, "a", "b", "", "169.254.0.0/30")
	self := peeringOf("b-a", 2, "b", "a", "", "")
	cidr, violation := ResolvePeering(self, []networkv1.NetworkPeering{older, self}, peeringRange)
	if cidr != "" || violation == nil || violation.Reason != ReasonPeeringExists {
		t.Fatalf("cidr %q violation %+v", cidr, violation)
	}
}

func networkNamed(name string, cidrs ...string) networkv1.Network {
	return networkv1.Network{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: networkv1.NetworkSpec{TenantRef: "acme", CIDRs: cidrs}}
}

func TestPeerLinksGiveEachSideItsOwnAddressAndTheOtherSidesRanges(t *testing.T) {
	peerings := []networkv1.NetworkPeering{peeringOf("a-b", 1, "a", "b", "", "169.254.0.4/30")}
	networks := []networkv1.Network{networkNamed("a", "10.1.0.0/16"), networkNamed("b", "10.2.0.0/16", "10.3.0.0/16")}
	got := PeerLinks("a", peerings, networks)
	want := []PeerLink{{RemoteVpc: "b", LocalIP: "169.254.0.5/30", RemoteIP: "169.254.0.6", RemoteRanges: []string{"10.2.0.0/16", "10.3.0.0/16"}}}
	if !slices.EqualFunc(got, want, equalLink) {
		t.Fatalf("a: %+v", got)
	}
	got = PeerLinks("b", peerings, networks)
	want = []PeerLink{{RemoteVpc: "a", LocalIP: "169.254.0.6/30", RemoteIP: "169.254.0.5", RemoteRanges: []string{"10.1.0.0/16"}}}
	if !slices.EqualFunc(got, want, equalLink) {
		t.Fatalf("b: %+v", got)
	}
}

func equalLink(a, b PeerLink) bool {
	return a.RemoteVpc == b.RemoteVpc && a.LocalIP == b.LocalIP && a.RemoteIP == b.RemoteIP && slices.Equal(a.RemoteRanges, b.RemoteRanges)
}

func TestPeerLinksSkipWhatIsNotReady(t *testing.T) {
	networks := []networkv1.Network{networkNamed("a", "10.1.0.0/16"), networkNamed("b", "10.2.0.0/16"), networkNamed("c", "10.3.0.0/16")}
	deleting := peeringOf("a-c", 2, "a", "c", "", "169.254.0.8/30")
	deleting.DeletionTimestamp = ptrTime(time.Unix(2000, 0))
	peerings := []networkv1.NetworkPeering{
		peeringOf("a-b", 1, "a", "b", "", ""),
		deleting,
		peeringOf("a-ghost", 3, "a", "ghost", "", "169.254.0.12/30"),
		peeringOf("c-b", 4, "c", "b", "", "169.254.0.16/30"),
	}
	if got := PeerLinks("a", peerings, networks); len(got) != 0 {
		t.Fatalf("links %+v", got)
	}
}

func TestPeerLinksAreSortedByRemoteVpc(t *testing.T) {
	networks := []networkv1.Network{networkNamed("a", "10.1.0.0/16"), networkNamed("b", "10.2.0.0/16"), networkNamed("c", "10.3.0.0/16")}
	peerings := []networkv1.NetworkPeering{
		peeringOf("a-c", 1, "a", "c", "", "169.254.0.0/30"),
		peeringOf("a-b", 2, "a", "b", "", "169.254.0.4/30"),
	}
	got := PeerLinks("a", peerings, networks)
	if len(got) != 2 || got[0].RemoteVpc != "b" || got[1].RemoteVpc != "c" {
		t.Fatalf("links %+v", got)
	}
}

func TestPeeringsOfNetworkNamesTheOtherSideToo(t *testing.T) {
	peerings := []networkv1.NetworkPeering{peeringOf("a-b", 1, "a", "b", "", ""), peeringOf("c-d", 2, "c", "d", "", "")}
	got := NetworksOfPeering(peerings[0])
	if len(got) != 2 || got[0].Name != "a" || got[1].Name != "b" {
		t.Fatalf("requests %+v", got)
	}
	if got := PeeringsOfNetwork(peerings, "d"); len(got) != 1 || got[0].Name != "c-d" {
		t.Fatalf("requests %+v", got)
	}
}

func TestPeeringOverlapRefusesOverlappingSidesAndIdenticalRoutes(t *testing.T) {
	networks := []networkv1.Network{*networkOf("a", "acme", "10.1.0.0/16"), *networkOf("b", "acme", "10.2.0.0/16"), *networkOfRanges("c", "acme", "10.9.0.0/16", "10.1.128.0/24"), *networkOf("d", "acme", "10.2.0.0/24"), *networkOf("e", "acme", "10.5.0.0/16"), *networkOf("f", "acme", "10.2.0.0/16")}
	cases := map[string]struct {
		self   networkv1.NetworkPeering
		others []networkv1.NetworkPeering
		bad    bool
	}{
		"disjoint":                     {peeringOf("a-b", 9, "a", "b", "", ""), nil, false},
		"overlapping pair":             {peeringOf("a-c", 9, "a", "c", "", ""), nil, true},
		"nested route of a peer":       {peeringOf("a-d", 9, "a", "d", "", ""), []networkv1.NetworkPeering{peeringOf("a-b", 1, "a", "b", "", "169.254.0.0/30")}, false},
		"identical route of a peer":    {peeringOf("a-f", 9, "a", "f", "", ""), []networkv1.NetworkPeering{peeringOf("a-b", 1, "a", "b", "", "169.254.0.0/30")}, true},
		"route of the other side":      {peeringOf("e-f", 9, "f", "e", "", ""), []networkv1.NetworkPeering{peeringOf("e-b", 1, "e", "b", "", "169.254.0.0/30")}, true},
		"older peer without a network": {peeringOf("e-f", 9, "e", "f", "", ""), []networkv1.NetworkPeering{peeringOf("e-b", 1, "e", "b", "", "")}, false},
		"newer peer without a network": {peeringOf("a-f", 1, "a", "f", "", ""), []networkv1.NetworkPeering{peeringOf("a-b", 9, "a", "b", "", "")}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			v := PeeringOverlap(tc.self, append(tc.others, tc.self), networks)
			if (v != nil) != tc.bad || (v != nil && v.Reason != ReasonCIDROverlap) {
				t.Fatalf("verdict %+v", v)
			}
		})
	}
}
