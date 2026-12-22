package cli

import (
	"crypto/rand"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
)

var certUsage = `usage:
  bedrock cert renew-ca [--pki-dir ` + defaultPKIDir + `] [--validity 87600h]
      Renew the k0s CA certificates of this controller with their keys.
  bedrock cert renew-ca --cert FILE --key FILE --out FILE [--validity 87600h]
      Renew one CA certificate with its key (bedrock-ca).
  bedrock cert install-ca --from DIR [--pki-dir ` + defaultPKIDir + `]
      Put renewed k0s CA certificates from DIR on this host.
`

var (
	defaultPKIDir = hostpaths.PKIDir(hostpaths.K0sDataDir)
	defaultK0sDir = hostpaths.K0sDataDir
	caBackupRoot  = hostpaths.CABackupDir
)

const (
	caBackupStamp    = "20060102T150405Z"
	kubeletConfName  = "kubelet.conf"
	adminConfName    = "admin.conf"
	certDateLayout   = "2006-01-02"
	caRenewNextSteps = `
The keys did not change, so every certificate keeps working with the old
and the new CA certificate. Before the old one expires:
  1. Copy %[1]s/{ca.crt,front-proxy-ca.crt,etcd/ca.crt} to a directory on
     every other host and run there: bedrock cert install-ca --from <dir>
  2. Restart k0s on one controller at a time (systemctl restart
     ` + hostpaths.ControllerUnitName + `), waiting for etcd and the Node; then ` + hostpaths.WorkerUnitName + ` on the
     workers.
  3. Give the new %[1]s/ca.crt to the clients that pinned the old one
     (kubeconfig files, join tokens: create new ones).
See docs/runbooks/renew-certificates.md.
`
)

func certCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, certUsage)
		return 2
	}
	switch args[0] {
	case "renew-ca":
		return certRenewCA(args[1:], time.Now(), stdout, stderr)
	case "install-ca":
		return certInstallCA(args[1:], time.Now(), stdout, stderr)
	}
	fmt.Fprint(stderr, certUsage)
	return 2
}

func caBackupDir(now time.Time) string {
	return filepath.Join(caBackupRoot, now.UTC().Format(caBackupStamp))
}

func certRenewCA(args []string, now time.Time, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("cert renew-ca", flag.ContinueOnError)
	flags.SetOutput(stderr)
	pkiDir := flags.String("pki-dir", defaultPKIDir, "k0s PKI directory")
	k0sDir := flags.String("k0s-dir", defaultK0sDir, "k0s data directory with kubelet.conf")
	backupDir := flags.String("backup-dir", caBackupDir(now), "where the old certificates go")
	validity := flags.Duration("validity", k0s.CAValidity, "lifetime of the renewed CA")
	certFile := flags.String("cert", "", "one CA certificate to renew (with --key and --out)")
	keyFile := flags.String("key", "", "the key of --cert")
	outFile := flags.String("out", "", "where the renewed certificate of --cert goes")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *certFile != "" || *keyFile != "" || *outFile != "" {
		return renewOneCA(*certFile, *keyFile, *outFile, now, *validity, stdout, stderr)
	}
	renewed, err := k0s.RenewK0sCAs(*pkiDir, *backupDir, now, *validity)
	for _, ca := range renewed {
		fmt.Fprintf(stdout, "%s: valid until %s, was %s (old certificate in %s)\n", ca.Name, ca.NewUntil.UTC().Format(certDateLayout), ca.OldUntil.UTC().Format(certDateLayout), ca.Backup)
	}
	if err != nil {
		return fail(stderr, err)
	}
	caPEM, err := os.ReadFile(filepath.Join(*pkiDir, "ca.crt"))
	if err != nil {
		return fail(stderr, err)
	}
	changed, err := k0s.InstallCA(caPEM, filepath.Join(*pkiDir, "ca.crt"), []string{filepath.Join(*k0sDir, kubeletConfName), filepath.Join(*pkiDir, adminConfName)}, filepath.Join(*backupDir, "kubeconfig"))
	for _, path := range changed {
		fmt.Fprintf(stdout, "updated the CA of %s\n", path)
	}
	if err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, caRenewNextSteps, *pkiDir)
	return 0
}

func renewOneCA(certFile, keyFile, outFile string, now time.Time, validity time.Duration, stdout, stderr io.Writer) int {
	if certFile == "" || keyFile == "" || outFile == "" {
		return fail(stderr, fmt.Errorf("--cert, --key and --out go together"))
	}
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		return fail(stderr, err)
	}
	keyPEM, err := os.ReadFile(keyFile)
	if err != nil {
		return fail(stderr, err)
	}
	renewed, err := k0s.RenewCA(certPEM, keyPEM, now, validity, rand.Reader)
	if err != nil {
		return fail(stderr, err)
	}
	if err := os.WriteFile(outFile, renewed, 0o644); err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "%s: valid until %s\n", outFile, now.Add(validity).UTC().Format(certDateLayout))
	return 0
}

func certInstallCA(args []string, now time.Time, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("cert install-ca", flag.ContinueOnError)
	flags.SetOutput(stderr)
	from := flags.String("from", "", "directory with the renewed ca.crt, front-proxy-ca.crt and etcd/ca.crt")
	pkiDir := flags.String("pki-dir", defaultPKIDir, "k0s PKI directory")
	k0sDir := flags.String("k0s-dir", defaultK0sDir, "k0s data directory with kubelet.conf")
	backupDir := flags.String("backup-dir", caBackupDir(now), "where the old files go")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *from == "" {
		return fail(stderr, fmt.Errorf("--from is required"))
	}
	var changed []string
	for _, name := range k0s.CAFiles {
		caPEM, err := os.ReadFile(filepath.Join(*from, name+".crt"))
		if os.IsNotExist(err) && name != "ca" {
			continue
		}
		if err != nil {
			return fail(stderr, err)
		}
		if name == k0s.OwnCA {
			certPath := filepath.Join(*pkiDir, name+".crt")
			own, renewed, until, err := k0s.RenewOwnCA(caPEM, certPath, filepath.Join(*pkiDir, name+".key"), filepath.Join(*backupDir, name), now)
			if err != nil {
				return fail(stderr, fmt.Errorf("%s: %w", name, err))
			}
			if own {
				if renewed {
					changed = append(changed, certPath)
				}
				fmt.Fprintf(stdout, "%s: this controller has its own %s (k0s makes one per controller), kept its key; valid until %s\n", name, name, until.UTC().Format(certDateLayout))
				continue
			}
		}
		var kubeconfigs []string
		if name == "ca" {
			kubeconfigs = []string{filepath.Join(*k0sDir, kubeletConfName), filepath.Join(*pkiDir, adminConfName)}
		}
		paths, err := k0s.InstallCA(caPEM, filepath.Join(*pkiDir, name+".crt"), kubeconfigs, filepath.Join(*backupDir, strings.ReplaceAll(name, "/", "-")))
		changed = append(changed, paths...)
		if err != nil {
			for _, path := range changed {
				fmt.Fprintf(stdout, "updated %s\n", path)
			}
			return fail(stderr, fmt.Errorf("%s: %w", name, err))
		}
	}
	for _, path := range changed {
		fmt.Fprintf(stdout, "updated %s\n", path)
	}
	if len(changed) == 0 {
		fmt.Fprintln(stdout, "nothing to change: this host already has the renewed CA")
		return 0
	}
	fmt.Fprintf(stdout, "old files in %s; restart k0s on this host (%s or %s) to load them\n", *backupDir, hostpaths.ControllerUnitName, hostpaths.WorkerUnitName)
	return 0
}
