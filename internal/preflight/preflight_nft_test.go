package preflight

import (
	"context"
	"errors"
	"strings"
	"testing"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/host"
)

func TestRunAndRunJoinNeedNftForTenantLegs(t *testing.T) {
	for name, run := range map[string]func(context.Context, host.Exec, host.Facts, []host.Device, platformv1.ClusterConfig, []string) []Result{"init": Run, "join": RunJoin} {
		t.Run(name, func(t *testing.T) {
			results := func(legs []platformv1.TenantLegSpec, nftErr error) []Result {
				cfg := goodConfig()
				cfg.Spec.Network.TenantLegs = legs
				e := goodExec()
				goodPath(e, cfg.Spec.API.VIP)
				e.Responses["nft --version"] = "nftables v1.0.9\n"
				if nftErr != nil {
					e.Errors["nft --version"] = nftErr
				}
				return run(context.Background(), e, goodFacts(), nil, cfg, []string{"ubuntu-24.04"})
			}
			legs := []platformv1.TenantLegSpec{{Interface: "br-public.30"}}
			missing := errors.New("executable file not found in $PATH")
			if got := results(legs, missing); !Blocked(got) || !strings.Contains(Format(got), "[fail] nftables: ") || !strings.Contains(Format(got), "install the package nftables") {
				t.Fatalf("results\n%s", Format(got))
			}
			if got := results(legs, nil); Blocked(got) || !strings.Contains(Format(got), "[ok] nftables") {
				t.Fatalf("results\n%s", Format(got))
			}
			if got := results(nil, missing); Blocked(got) || strings.Contains(Format(got), "nftables") {
				t.Fatalf("a cluster without tenant legs needs no nft\n%s", Format(got))
			}
		})
	}
}
