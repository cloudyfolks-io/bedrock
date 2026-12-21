package fabric

import "testing"

func TestVpcPolicyRoutes(t *testing.T) {
	m := Meta{Name: "acme"}
	u := Vpc(m, VpcSpec{PolicyRoutes: []PolicyRoute{
		{Priority: 31000, Match: "ip4.src == 10.1.0.0/16", Action: "reroute", NextHopIP: "100.66.0.2"},
		{Priority: 31010, Match: "ip4.dst == 10.0.0.0/8", Action: "allow", NextHopIP: "100.66.0.2"},
		{Priority: 31020, Match: "tcp.dst == 25", Action: "drop", NextHopIP: "100.66.0.2"},
	}})
	equal(t, spec(t, u), vpcDefaults(map[string]any{
		"policyRoutes": []any{
			map[string]any{"priority": int64(31000), "match": "ip4.src == 10.1.0.0/16", "action": "reroute", "nextHopIP": "100.66.0.2"},
			map[string]any{"priority": int64(31010), "match": "ip4.dst == 10.0.0.0/8", "action": "allow"},
			map[string]any{"priority": int64(31020), "match": "tcp.dst == 25", "action": "drop"},
		},
	}))
}

func TestVpcOmitsEmptyPolicyRoutes(t *testing.T) {
	for _, routes := range [][]PolicyRoute{nil, {}} {
		got := spec(t, Vpc(Meta{Name: "acme"}, VpcSpec{PolicyRoutes: routes}))
		if _, found := got["policyRoutes"]; found {
			t.Fatalf("unexpected policyRoutes in %#v", got)
		}
	}
}

func TestOvnEipLRPAt(t *testing.T) {
	m := Meta{Name: "egress-port"}
	u := OvnEipLRPAt(m, "provider-services", "100.66.0.2")
	if u.GroupVersionKind() != OvnEipGVK || u.GetName() != m.Name {
		t.Fatalf("unexpected identity %v", u.Object)
	}
	equal(t, spec(t, u), map[string]any{"externalSubnet": "provider-services", "type": "lrp", "v4Ip": "100.66.0.2"})
	equal(t, spec(t, OvnEipLRP(m, "provider-services")), map[string]any{"externalSubnet": "provider-services", "type": "lrp"})
}
