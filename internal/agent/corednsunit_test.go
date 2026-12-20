package agent

import "testing"

func TestWithCoreDNSDisabled(t *testing.T) {
	cases := []struct {
		name    string
		unit    string
		want    string
		changed bool
	}{
		{"equals form", "ExecStart=/k0s controller --disable-components=a,helm --enable-worker\n", "ExecStart=/k0s controller --disable-components=a,helm,coredns --enable-worker\n", true},
		{"space form", "ExecStart=/k0s controller --disable-components a,helm\n", "ExecStart=/k0s controller --disable-components a,helm,coredns\n", true},
		{"line continuation", "ExecStart=/k0s controller --disable-components=a \\\n  --enable-worker\n", "ExecStart=/k0s controller --disable-components=a,coredns \\\n  --enable-worker\n", true},
		{"already disabled", "ExecStart=/k0s controller --disable-components=a,coredns,helm\n", "ExecStart=/k0s controller --disable-components=a,coredns,helm\n", false},
		{"similar name", "ExecStart=/k0s controller --disable-components=my-coredns\n", "ExecStart=/k0s controller --disable-components=my-coredns,coredns\n", true},
		{"no flag", "ExecStart=/k0s controller --enable-worker\n", "ExecStart=/k0s controller --enable-worker\n", false},
	}
	for _, tc := range cases {
		got, changed := withCoreDNSDisabled(tc.unit)
		if got != tc.want || changed != tc.changed {
			t.Errorf("%s: got %q %v, want %q %v", tc.name, got, changed, tc.want, tc.changed)
		}
	}
}

func TestWithDisabledComponentsAddsTheEndpointReconciler(t *testing.T) {
	cases := []struct {
		name    string
		unit    string
		want    string
		changed bool
	}{
		{"lab.31 unit", "ExecStart=/k0s controller --disable-components=konnectivity-server,metrics-server,helm,coredns --enable-worker\n", "ExecStart=/k0s controller --disable-components=konnectivity-server,metrics-server,helm,coredns,endpoint-reconciler --enable-worker\n", true},
		{"older unit", "ExecStart=/k0s controller --disable-components=helm\n", "ExecStart=/k0s controller --disable-components=helm,coredns,endpoint-reconciler\n", true},
		{"done", "ExecStart=/k0s controller --disable-components=coredns,endpoint-reconciler\n", "ExecStart=/k0s controller --disable-components=coredns,endpoint-reconciler\n", false},
		{"no flag", "ExecStart=/k0s worker\n", "ExecStart=/k0s worker\n", false},
	}
	for _, tc := range cases {
		got, changed := withDisabledComponents(tc.unit)
		if got != tc.want || changed != tc.changed {
			t.Errorf("%s: got %q %v, want %q %v", tc.name, got, changed, tc.want, tc.changed)
		}
	}
}
