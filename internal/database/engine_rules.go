package database

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
)

func CheckEngineRules(spec databasev1.DatabaseSpec, class databasev1.DatabaseClassSpec) *Refusal {
	switch spec.Engine {
	case databasev1.DatabaseEnginePostgreSQL:
		if spec.Restore != nil && spec.Restore.HasInexactTargetTime() {
			return &Refusal{Reason: ReasonRestoreTimeUnsupported, Message: "the restore target time exceeds PostgreSQL microsecond precision"}
		}
	case databasev1.DatabaseEngineValkey:
		return checkValkeyRules(spec, class)
	case databasev1.DatabaseEngineMySQL:
		return checkMySQLRules(spec)
	}
	return nil
}

func checkValkeyRules(spec databasev1.DatabaseSpec, class databasev1.DatabaseClassSpec) *Refusal {
	switch {
	case class.HighAvailability:
		return &Refusal{Reason: ReasonInstancesUnsupported, Message: "Valkey runs as one instance: choose a class without high availability"}
	case spec.Backup.Enabled:
		return &Refusal{Reason: ReasonBackupUnsupported, Message: "a Valkey database has no backups: set backup.enabled to false"}
	case spec.Restore != nil:
		return &Refusal{Reason: ReasonRestoreUnsupported, Message: "a Valkey database has no restore"}
	}
	return nil
}

func checkMySQLRules(spec databasev1.DatabaseSpec) *Refusal {
	if spec.Restore != nil && spec.Restore.TargetTime != nil {
		return &Refusal{Reason: ReasonRestoreTimeUnsupported, Message: "a MySQL restore has no target time: remove restore.targetTime"}
	}
	return nil
}

func SchemaRefusal(engine string) *Refusal {
	if engine == databasev1.DatabaseEngineValkey {
		return &Refusal{Reason: ReasonUnsupportedForEngine, Message: "a Valkey database has one database named app and no schema objects"}
	}
	return nil
}

func engineRulesRefusal(ctx context.Context, c client.Reader, db databasev1.Database) (*Refusal, error) {
	var class databasev1.DatabaseClass
	err := c.Get(ctx, client.ObjectKey{Name: db.Spec.Class}, &class)
	if apierrors.IsNotFound(err) {
		return CheckEngineRules(db.Spec, databasev1.DatabaseClassSpec{}), nil
	}
	if err != nil {
		return nil, err
	}
	return CheckEngineRules(db.Spec, class.Spec), nil
}
