import json
import os
import subprocess
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]

# A fake kubectl keeps Hosts, Addons, volume claims and namespaces as files
# in $STATE and logs every call.
PRELUDE = r"""
source hack/e2e/lib.sh
source hack/e2e/tenant/restore.sh
sleep() { :; }
kubectl() {
  printf '%s\n' "$*" >>"$CALLS"
  case "$*" in
    'get hosts -o json')
      jq -s '{items: .}' "$STATE"/host-*.json ;;
    'patch host '*' --type merge -p '*)
      jq --argjson patch "$7" '.spec.management.enabled = $patch.spec.management.enabled | if .spec.management.enabled == null then del(.spec.management.enabled) else . end' \
        "$STATE/host-$3.json" >"$STATE/tmp" && mv "$STATE/tmp" "$STATE/host-$3.json" ;;
    'get host '*'.reason}')
      jq -r 'if .spec.management.enabled == true then "Applied" else "ManagementDisabled" end' "$STATE/host-$3.json" ;;
    'get addon '*' -o json')
      cat "$STATE/addon-$3.json" ;;
    'patch addon '*' --type json -p '*)
      jq --argjson patch "$7" '.spec = $patch[0].value' "$STATE/addon-$3.json" >"$STATE/tmp" && mv "$STATE/tmp" "$STATE/addon-$3.json" ;;
    'patch addon '*' --type merge -p '*)
      jq --argjson patch "$7" '.spec += $patch.spec' "$STATE/addon-$3.json" >"$STATE/tmp" && mv "$STATE/tmp" "$STATE/addon-$3.json" ;;
    'get addon '*'.reason}')
      jq -r 'if .spec.enabled then "Ready" else "Disabled" end' "$STATE/addon-$3.json" ;;
    '-n monitoring get pvc -o json')
      jq -Rn '{items: [inputs | select(length > 0) | {metadata: {name: .}}]}' "$STATE/pvcs" ;;
    '-n monitoring delete pvc '*)
      grep -vxF -- "$5" "$STATE/pvcs" >"$STATE/tmp" || true; mv "$STATE/tmp" "$STATE/pvcs" ;;
    'get namespace '*' --ignore-not-found -o name')
      grep -xF -- "$3" "$STATE/namespaces" | sed 's|^|namespace/|' || true ;;
    'get namespace '*)
      grep -qxF -- "$3" "$STATE/namespaces" ;;
    'delete namespace '*)
      grep -vxF -- "$3" "$STATE/namespaces" >"$STATE/tmp" || true; mv "$STATE/tmp" "$STATE/namespaces" ;;
    'get setting '*' -o json')
      cat "$STATE/setting-$3.json" ;;
    'patch setting '*' --type json -p '*)
      jq --argjson patch "$7" '.spec = $patch[0].value' "$STATE/setting-$3.json" >"$STATE/tmp" && mv "$STATE/tmp" "$STATE/setting-$3.json" ;;
    'patch setting '*' --type merge -p '*)
      jq --argjson patch "$7" '.spec = ((.spec // {}) + $patch.spec)' "$STATE/setting-$3.json" >"$STATE/tmp" && mv "$STATE/tmp" "$STATE/setting-$3.json" ;;
    'get cluster.platform.cloudyfolks.io cluster -o jsonpath={.spec.managementCIDR}')
      cat "$STATE/cidr" ;;
    'patch cluster.platform.cloudyfolks.io cluster --type merge -p '*)
      jq -r '.spec.managementCIDR // empty' <<<"$7" >"$STATE/cidr" ;;
    *) echo "unexpected kubectl $*" >&2; return 1 ;;
  esac
}
"""


class TenantRestoreTest(unittest.TestCase):
    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        base = Path(self.directory.name)
        self.state, self.work, self.calls = base / "state", base / "work", base / "calls"
        self.state.mkdir()
        self.work.mkdir()
        self.calls.write_text("")
        for name in ("pvcs", "namespaces", "cidr"):
            (self.state / name).write_text("")

    def host(self, name, enabled=None):
        spec = {} if enabled is None else {"management": {"enabled": enabled}}
        (self.state / f"host-{name}.json").write_text(json.dumps({"metadata": {"name": name}, "spec": spec}))

    def host_enabled(self, name):
        return json.loads((self.state / f"host-{name}.json").read_text())["spec"].get("management", {}).get("enabled")

    def addon(self, name, spec):
        (self.state / f"addon-{name}.json").write_text(json.dumps({"metadata": {"name": name}, "spec": spec}))

    def addon_spec(self, name):
        return json.loads((self.state / f"addon-{name}.json").read_text())["spec"]

    def run_script(self, script, check=True):
        result = subprocess.run(
            ["bash", "-euo", "pipefail", "-c", PRELUDE + script], cwd=ROOT, text=True,
            env=dict(os.environ, STATE=str(self.state), CALLS=str(self.work.parent / "calls"), workdir=str(self.work)),
            capture_output=True, timeout=30,
        )
        if check and result.returncode != 0:
            self.fail(f"rc {result.returncode}\nstdout:\n{result.stdout}\nstderr:\n{result.stderr}")
        return result

    def test_records_once_and_restores_newest_first(self):
        out = self.run_script("""
            restore_record a echo first
            restore_record b echo second "with  spaces" '{"x": "y z"}'
            restore_record a echo never
            restore_run
            test ! -e "$workdir/restore"
        """).stdout.splitlines()
        self.assertEqual(out, ["--- restore b", 'second with  spaces {"x": "y z"}', "--- restore a", "first"])

    def test_a_failed_record_stays_and_fails_the_run(self):
        result = self.run_script("""
            restore_record a echo ran-a
            restore_record b false
            restore_record c echo ran-c
            if restore_run; then exit 3; fi
            cut -f1 "$workdir/restore"
        """)
        self.assertEqual(result.stdout.splitlines(), ["--- restore c", "ran-c", "--- restore b", "--- restore a", "ran-a", "b"])
        self.assertIn("Could not restore b: false", result.stderr)

    def test_a_prefix_runs_only_the_records_of_one_step(self):
        out = self.run_script("""
            restore_record step/one echo one
            restore_record other echo other
            restore_record step/two echo two
            restore_run step/
            cut -f1 "$workdir/restore"
        """).stdout.splitlines()
        self.assertEqual(out, ["--- restore step/two", "two", "--- restore step/one", "one", "other"])

    # Round 6: network_host_guard left management on for every Host.
    def test_host_management_goes_back_to_what_each_host_had(self):
        self.host("e2e-0", True)
        self.host("e2e-1", False)
        self.host("e2e-2")
        self.run_script("""
            record_host_management host-guard
            for host in e2e-0 e2e-1 e2e-2; do
              kubectl patch host "$host" --type merge -p '{"spec":{"management":{"enabled":true}}}'
            done
            record_host_management host-guard
            restore_run host-guard/
        """)
        self.assertEqual([self.host_enabled(n) for n in ("e2e-0", "e2e-1", "e2e-2")], [True, False, None])
        calls = self.calls.read_text()
        self.assertIn("get host e2e-1 -o jsonpath={.status.conditions[?(@.type==\"ManagementApplied\")].reason}", calls)
        self.assertNotIn("get host e2e-0 -o jsonpath", calls)

    def test_the_management_network_is_removed_only_if_the_step_set_it(self):
        self.run_script("""
            record_management_cidr host-guard
            kubectl patch cluster.platform.cloudyfolks.io cluster --type merge -p '{"spec":{"managementCIDR":"10.0.0.0/24"}}'
            restore_run host-guard/
        """)
        self.assertEqual((self.state / "cidr").read_text().strip(), "")
        (self.state / "cidr").write_text("10.0.0.0/24\n")
        self.run_script("""
            record_management_cidr host-guard
            test ! -e "$workdir/restore"
        """)

    # Round 6: the suite left the loki addon on, with its volume claim.
    def test_an_addon_that_was_off_is_turned_off_and_its_new_claims_deleted(self):
        self.addon("loki", {"enabled": False, "values": {"retention": "7d"}})
        (self.state / "pvcs").write_text("data-other-0\n")
        self.run_script("""
            record_addon loki monitoring
            kubectl patch addon loki --type json -p '[{"op":"replace","path":"/spec","value":{"enabled":true,"values":{"persistence.size":"2Gi"}}}]'
            printf 'storage-loki-0\\n' >>"$STATE/pvcs"
            record_addon loki monitoring
            restore_run
        """)
        self.assertEqual(self.addon_spec("loki"), {"enabled": False, "values": {"retention": "7d"}})
        self.assertEqual((self.state / "pvcs").read_text().split(), ["data-other-0"])

    def test_an_addon_that_was_on_keeps_its_claims(self):
        self.addon("loki", {"enabled": True})
        (self.state / "pvcs").write_text("storage-loki-0\n")
        self.run_script("""
            record_addon loki monitoring
            kubectl patch addon loki --type json -p '[{"op":"replace","path":"/spec","value":{"enabled":true,"values":{"x":"y"}}}]'
            restore_run
        """)
        self.assertEqual(self.addon_spec("loki"), {"enabled": True})
        self.assertEqual((self.state / "pvcs").read_text().split(), ["storage-loki-0"])
        self.assertNotIn("delete pvc", self.calls.read_text())

    def test_an_addon_without_claims_is_turned_off(self):
        self.addon("clusters", {"enabled": False})
        self.run_script("""
            record_addon clusters
            kubectl patch addon clusters --type json -p '[{"op":"replace","path":"/spec","value":{"enabled":true}}]'
            restore_run
        """)
        self.assertEqual(self.addon_spec("clusters"), {"enabled": False})

    # Round 6: the suite left the namespace objectstorage-e2e.
    def test_a_namespace_the_suite_created_is_deleted(self):
        self.run_script("""
            record_namespace objectstorage-e2e
            printf 'objectstorage-e2e\\n' >>"$STATE/namespaces"
            record_namespace objectstorage-e2e
            restore_run
        """)
        self.assertEqual((self.state / "namespaces").read_text().split(), [])

    def test_a_namespace_that_was_there_stays(self):
        (self.state / "namespaces").write_text("objectstorage-e2e\n")
        self.run_script("""
            record_namespace objectstorage-e2e
            restore_run
        """)
        self.assertEqual((self.state / "namespaces").read_text().split(), ["objectstorage-e2e"])

    # Round 7: the next run failed at network_underlay ("vpc external" with
    # provider-services) because network_services_identity kept its Settings.
    def test_the_services_settings_go_back_to_what_they_were(self):
        for name, spec in (("network.services.provider-network", {}), ("network.services.identity-range", {"value": ""}),
                           ("network.services.resolver", {"value": "198.51.100.1"})):
            (self.state / f"setting-{name}.json").write_text(json.dumps({"metadata": {"name": name}, "spec": spec}))
        self.run_script("""
            source hack/e2e/tenant/network.sh
            TENANT=acme
            wait_not_empty() { :; }
            wait_reason() { :; }
            kubectl_real=$(declare -f kubectl)
            eval "fake_$kubectl_real"
            kubectl() {
              case "$*" in
                'get network '*|'get ovn-eips'*|'get ovn-snat-rules'*|'get vpcs'*) return 0 ;;
                *) fake_kubectl "$@" ;;
              esac
            }
            services_checks || true
            test "$(jq -r .spec.value "$STATE/setting-network.services.provider-network.json")" = services
            restore_run
        """)
        specs = {name: json.loads((self.state / f"setting-{name}.json").read_text())["spec"]
                 for name in ("network.services.provider-network", "network.services.identity-range", "network.services.resolver")}
        self.assertEqual(specs, {"network.services.provider-network": {}, "network.services.identity-range": {"value": ""},
                                 "network.services.resolver": {"value": "198.51.100.1"}})

    def test_the_steps_record_before_they_change(self):
        steps = ROOT / "hack/e2e/tenant"
        for file, record, change in [
            ("addons.sh", "record_addon loki monitoring", "kubectl patch addon loki --type merge -p '{\"spec\":{\"enabled\":true"),
            ("objectstorage.sh", "record_namespace objectstorage-e2e", "kubectl create namespace objectstorage-e2e"),
            ("objectstorage-iam.sh", 'record_namespace "$spike_namespace"', 'kubectl create namespace "$spike_namespace"'),
            ("network.sh", "record_host_management host-guard", "\n  enable_management_on_every_host"),
            ("network.sh", "record_management_cidr host-guard", '\n  ensure_management_cidr "$(host_management_cidr)"\n  record_host_management'),
            ("network.sh", "record_setting \"$setting\"", "\n  services_settings services "),
        ]:
            text = (steps / file).read_text()
            self.assertIn(record, text, file)
            self.assertLess(text.index(record), text.index(change), f"{file}: {record}")
        network = (steps / "network.sh").read_text()
        cleanup = network[network.index("host_guard_cleanup() {"):network.index("host_guard_checks() {")]
        self.assertLess(cleanup.index("restore_guard_legs"), cleanup.index("restore_run host-guard/"))

    # clusters.sh is pinned by the release smoke harness (SQLITE_HARNESS),
    # which sources it without restore.sh: the record lives in e2e-tenant.sh.
    def test_the_pinned_clusters_step_is_recorded_by_the_suite(self):
        pinned = (ROOT / "hack/e2e/tenant/clusters.sh").read_text()
        self.assertNotIn("record_", pinned)
        harness = (ROOT / "hack/e2e-tenant.sh").read_text()
        wrapper = harness[harness.index("if declare -F clusters_proof_enable_addon"):harness.index("run_step() {")]
        self.addon("clusters", {"enabled": False})
        self.run_script("""
            source hack/e2e/tenant/clusters.sh
            wait_condition() { :; }
            wait_jsonpath() { :; }
        """ + wrapper + """
            clusters_proof_enable_addon
            restore_run
        """)
        calls = self.calls.read_text()
        self.assertLess(calls.index("get addon clusters -o json"), calls.index("patch addon clusters --type merge"))
        self.assertEqual(self.addon_spec("clusters"), {"enabled": False})

    def test_the_exit_trap_restores_on_success_and_failure(self):
        harness = (ROOT / "hack/e2e-tenant.sh").read_text()
        dump = harness[harness.index("dump() {"):harness.index("trap dump EXIT")]
        self.assertEqual(dump.count("restore_run"), 3)
        failure, success = dump.split("exit \"$status\"", 1)
        self.assertIn("(restore_run)", failure)
        self.assertLess(failure.index("(restore_run)"), failure.index('rm -rf "$workdir" || true'))
        self.assertLess(success.index("restore_run"), success.index('rm -rf "$workdir"'))
        self.assertIn("for step_file in restore ", harness)


if __name__ == "__main__":
    unittest.main()
