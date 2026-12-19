package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
)

// certRenewMarker holds the last grant of a certificate renewal this host
// acted on, so one grant restarts k0s at most once, also across an agent
// restart in the middle of it.
const certRenewMarker = "var/lib/bedrock/certificate-renew"

// RenewCertificates restarts k0s on a controller once per grant of the
// operator (annotation bedrock.cloudyfolks.io/certificate-renew). k0s creates
// every certificate its CAs sign again when the controller starts, so the
// restart renews them for another year. It then waits until the new
// certificates are on disk and the local API server and etcd answer.
func RenewCertificates(ctx context.Context, c client.Client, deps Deps) error {
	var own v1alpha1.Host
	if err := c.Get(ctx, client.ObjectKey{Name: deps.Node}, &own); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !certRenewWanted(own, deps) {
		return nil
	}
	upgrading, err := nodeUpgrading(ctx, c, deps.Node)
	if err != nil || upgrading {
		return err
	}
	return renewCertificates(ctx, deps, own.Annotations[v1alpha1.AnnotationCertificateRenew])
}

func certRenewWanted(own v1alpha1.Host, deps Deps) bool {
	if !v1alpha1.HostHasRole(own, v1alpha1.RoleControlPlane) || !v1alpha1.CertificateRenewGrantFresh(own, deps.Now()) {
		return false
	}
	return readCertRenewMarker(deps.Root) != own.Annotations[v1alpha1.AnnotationCertificateRenew]
}

func renewCertificates(ctx context.Context, deps Deps, grant string) error {
	if err := writeCertRenewMarker(deps.Root, grant); err != nil {
		return err
	}
	logLine(fmt.Sprintf("certificates: restarting %s to renew the k0s certificates (grant %s)", k0sControllerUnit, grant))
	handOffEtcdLeader(ctx, deps)
	if _, err := deps.Exec.Run(ctx, "systemctl", "restart", "--no-block", k0sControllerUnit); err != nil {
		return fmt.Errorf("certificates: restart %s: %w", k0sControllerUnit, err)
	}
	renewBy := deps.Now().Add(v1alpha1.CertificateRenewBefore)
	observed, err := waitClear(ctx, deps.K0sTimeout, deps.K0sPoll, func(probeCtx context.Context) string {
		return certRenewProblem(probeCtx, deps, renewBy)
	})
	if err != nil && ctx.Err() == nil {
		return fmt.Errorf("certificates: k0s did not come back with renewed certificates within %s: %s", deps.K0sTimeout, observed)
	}
	if err == nil {
		logLine("certificates: k0s renewed its certificates")
	}
	return err
}

func certRenewProblem(ctx context.Context, deps Deps, renewBy time.Time) string {
	notAfter := renewableCertificatesNotAfter(deps.Root)
	if notAfter == nil {
		return "no k0s certificate on disk"
	}
	if notAfter.Time.Before(renewBy) {
		return fmt.Sprintf("a k0s certificate still expires at %s", notAfter.UTC().Format(time.RFC3339))
	}
	return bounded(ctx, deps.ProbeTimeout, func(probeCtx context.Context) string {
		if problem := apiProblem(probeCtx, deps.Exec, deps.Root, "/readyz"); problem != "" {
			return problem
		}
		return apiProblem(probeCtx, deps.Exec, deps.Root, "/readyz/etcd")
	})
}

func readCertRenewMarker(root string) string {
	raw, err := os.ReadFile(filepath.Join(root, certRenewMarker))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func writeCertRenewMarker(root, grant string) error {
	path := filepath.Join(root, certRenewMarker)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("certificates: marker: %w", err)
	}
	return os.WriteFile(path, []byte(grant+"\n"), 0o600)
}
