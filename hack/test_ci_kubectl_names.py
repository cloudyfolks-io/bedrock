import re
import subprocess
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]

# kubectl takes the first API group by name for a kind that several groups
# have. For these kinds that is the group of another component: Fabric,
# k0smotron, k0s, KubeVirt or the CSI snapshotter. A role is one of Kubernetes
# RBAC, not a custom role of a project, and a service account is one of the core
# group, whose short name sa says so.
SHADOWED = {
    "cluster": "platform",
    "clusterconfig": "platform",
    "loadbalancer": "network",
    "role": "iam",
    "serviceaccount": "iam",
    "subnet": "network",
    "virtualmachinerestore": "storage",
    "volumesnapshot": "storage",
}
KIND = rf"(?P<kind>{'|'.join(SHADOWED)})s?(?=[ ,`/]|$)"
FLAGS = r"(?:\s+(?:-n\s+\S+|-\S+))*"
COMMANDS = [
    re.compile(rf"kubectl\b.*?\s(?:get|describe|delete|patch|edit|annotate|label|explain){FLAGS}\s+(?:[\w.-]+,)*{KIND}"),
    re.compile(rf"\bkubectl wait .*\s{KIND}/"),
    re.compile(rf"\bwait_(?:condition|reason|gone)\s+\d+\s+{KIND}"),
    re.compile(rf"\bcondition_(?:status|reason)\s+{KIND}"),
    re.compile(rf"\bwait_\w+\s.*\sget\s+{KIND}"),
]


def shadowed(line):
    return next((match["kind"] for command in COMMANDS if (match := command.search(line))), None)


class KubectlNamesTest(unittest.TestCase):
    def test_finds_a_short_name(self):
        for line in (
            "kubectl get cluster cluster -o yaml",
            'kubectl -n "$NS" delete subnet peer --ignore-not-found',
            "kubectl get networks,subnets -A",
            "kubectl get roles",
            "kubectl -n acme-web get serviceaccounts",
            "wait_condition 300 cluster cluster UploadReady True",
            'wait_jsonpath 60 "" -n "$NS" get loadbalancer clb',
            "kubectl wait --for=condition=Available cluster/cluster",
        ):
            self.assertIsNotNone(shadowed(line), line)
        for line in (
            "kubectl get cluster.platform.cloudyfolks.io cluster",
            "kubectl patch addon clusters --type merge",
            "kubectl get kubernetescluster kc",
            "wait_condition 300 addon clusters Ready True",
            "kubectl get subnets.fabric.cloudyfolks.io",
            "kubectl get rolebinding bedrock-project-owner",
            "kubectl get roles.rbac.authorization.k8s.io",
            "kubectl -n monitoring delete rolebinding,sa metering-reader",
            "kubectl -n acme-web get serviceaccounts.iam.cloudyfolks.io",
        ):
            self.assertIsNone(shadowed(line), line)

    def test_scripts_and_docs_name_the_group(self):
        files = subprocess.run(
            ["git", "ls-files", "hack/*.sh", "docs/*.md", "manifests/*alerts.yaml"], cwd=ROOT, check=True, capture_output=True, text=True
        ).stdout.split()
        self.assertGreater(len(files), 50)
        found = [
            f"{name}:{number}: write {kind}.{SHADOWED[kind]}.cloudyfolks.io"
            for name in files
            for number, line in enumerate((ROOT / name).read_text().splitlines(), 1)
            if (kind := shadowed(line))
        ]
        self.assertEqual(found, [])


if __name__ == "__main__":
    unittest.main()
