package release

import "testing"

// TestVMOnAnOldLauncherAlertsAfterADay evaluates the alert with promtool. A
// roll of KubeVirt leaves every VM on an old launcher until its migration.
func TestVMOnAnOldLauncherAlertsAfterADay(t *testing.T) {
	promtoolRuleTest(t, "bedrock-operator", "outdated-launcher.test.yaml")
}
