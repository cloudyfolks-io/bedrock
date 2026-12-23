package audit

import "github.com/cloudyfolks-io/bedrock/internal/hostpaths"

const (
	Dir           = hostpaths.AuditDir
	PolicyFile    = "policy.yaml"
	ConfigMapName = "bedrock-audit-policy"
	LogDir        = hostpaths.AuditLogDir
	LogFile       = "audit.log"
)

func Args() map[string]string {
	return map[string]string{
		"audit-policy-file":   Dir + "/" + PolicyFile,
		"audit-log-path":      LogDir + "/" + LogFile,
		"audit-log-maxsize":   "100",
		"audit-log-maxbackup": "10",
	}
}
