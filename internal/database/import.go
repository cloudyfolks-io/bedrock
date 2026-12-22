package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/database/engine"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
)

var (
	errImportBinding    = errors.New("the import material is bound to a different database")
	errMissingImportTLS = errors.New("the imported customer TLS Secret is missing")
	errInvalidImportTLS = errors.New("the imported customer TLS Secret is invalid")
)

func readImport(ctx context.Context, reader client.Reader, db databasev1.Database, name, source string) (*corev1.Secret, error) {
	if db.UID == "" {
		return nil, nil
	}
	var secret corev1.Secret
	bound := databasev1.BoundDatabaseImportName(name, string(db.UID))
	if err := reader.Get(ctx, client.ObjectKey{Namespace: databasev1.DatabaseImportNamespace, Name: bound}, &secret); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if secret.Annotations[databasev1.DatabaseImportProject] != db.Namespace ||
		secret.Annotations[databasev1.DatabaseImportTarget] != db.Name ||
		secret.Annotations[databasev1.DatabaseImportTargetUID] != string(db.UID) ||
		secret.Annotations[databasev1.DatabaseImportSource] != "databases/"+source {
		return nil, errImportBinding
	}
	return &secret, nil
}

func importedTLS(ctx context.Context, reader client.Reader, db databasev1.Database) (*corev1.Secret, error) {
	secret, err := readImport(ctx, reader, db, databasev1.DatabaseImportTLSName(db.Name), db.Name)
	if err != nil {
		return nil, err
	}
	if secret == nil {
		if hasLegacyEndpoint(db) {
			return nil, errMissingImportTLS
		}
		return nil, nil
	}
	if db.Spec.Endpoint == nil {
		return nil, fmt.Errorf("%w: the database has no endpoint", errInvalidImportTLS)
	}
	if secret.Type != corev1.SecretTypeTLS {
		return nil, fmt.Errorf("%w: use a Secret of type kubernetes.io/tls", errInvalidImportTLS)
	}
	if err := databasev1.CheckDatabaseTLS(db.Spec.Endpoint.Address, secret.Data["tls.crt"], secret.Data["tls.key"], secret.Data["ca.crt"]); err != nil {
		return nil, fmt.Errorf("%w: %w", errInvalidImportTLS, err)
	}
	return secret, nil
}

func engineUsesImportedTLS(db databasev1.Database, primary *unstructured.Unstructured) bool {
	if primary == nil {
		return false
	}
	name := databasev1.BoundDatabaseImportName(databasev1.DatabaseImportTLSName(db.Name), string(db.UID))
	switch db.Spec.Engine {
	case databasev1.DatabaseEnginePostgreSQL:
		secret, _, _ := unstructured.NestedString(primary.Object, "spec", "certificates", "serverTLSSecret")
		return secret == name
	case databasev1.DatabaseEngineMySQL:
		secret, _, _ := unstructured.NestedString(primary.Object, "spec", "sslSecretName")
		return secret == name
	case databasev1.DatabaseEngineValkey:
		volumes, _, _ := unstructured.NestedSlice(primary.Object, "spec", "template", "spec", "volumes")
		for _, volume := range volumes {
			fields, _ := volume.(map[string]any)
			secret, _, _ := unstructured.NestedString(fields, "secret", "secretName")
			if secret == name {
				return true
			}
		}
	}
	return false
}

func importedRestore(ctx context.Context, reader client.Reader, db databasev1.Database) (*engine.RestoreBackup, error) {
	backup, _, err := importedRestoreMaterial(ctx, reader, db)
	return backup, err
}

func importedRestoreMaterial(ctx context.Context, reader client.Reader, db databasev1.Database) (*engine.RestoreBackup, *corev1.Secret, error) {
	if db.Spec.Restore == nil {
		return nil, nil, nil
	}
	source := db.Spec.Restore.SourceUID
	secret, err := readImport(ctx, reader, db, databasev1.DatabaseImportBackupName(source), source)
	if err != nil {
		return nil, nil, err
	}
	if secret == nil {
		if db.Spec.Engine == databasev1.DatabaseEnginePostgreSQL && db.Annotations[databasev1.DatabaseImportMarker] == "true" {
			return nil, nil, errors.New("the UID-bound PostgreSQL import backup Secret is missing")
		}
		return nil, nil, nil
	}
	bucket, prefix, server := string(secret.Data["bucket"]), string(secret.Data["prefix"]), string(secret.Data["serverName"])
	ownedServer := server == source || (db.Spec.Engine == databasev1.DatabaseEnginePostgreSQL && server == "db-"+source)
	if bucket == "" || strings.ContainsAny(bucket, "/?#%@") || prefix != source || !ownedServer ||
		len(secret.Data["ACCESS_KEY_ID"]) == 0 || len(secret.Data["ACCESS_SECRET_KEY"]) == 0 {
		return nil, nil, fmt.Errorf("the imported backup location or credentials are incomplete")
	}
	destination := string(secret.Data["destination"])
	if db.Spec.Engine == databasev1.DatabaseEngineMySQL {
		base := "s3://" + bucket + "/" + prefix + "/"
		suffix := strings.TrimPrefix(destination, base)
		if suffix == destination || suffix == "" || strings.ContainsAny(suffix, "/?#%") {
			return nil, nil, fmt.Errorf("the imported MySQL backup destination is outside its source prefix")
		}
	}
	point, err := importedPostgresPoint(db, secret)
	if err != nil {
		return nil, nil, err
	}
	return &engine.RestoreBackup{Bucket: bucket, Prefix: prefix, ServerName: server, SecretName: secret.Name, Destination: destination, Postgres: point}, secret, nil
}

func importedPostgresPoint(db databasev1.Database, secret *corev1.Secret) (*engine.PostgresRestorePoint, error) {
	id, hasID := secret.Data[databasev1.DatabaseImportBackupID]
	immediate, hasImmediate := secret.Data[databasev1.DatabaseImportTargetImmediate]
	at, hasTime := secret.Data[databasev1.DatabaseImportTargetTime]
	if !hasID && !hasTime && !hasImmediate {
		return nil, nil
	}
	if db.Spec.Engine != databasev1.DatabaseEnginePostgreSQL || !hasID || hasTime == hasImmediate ||
		(hasImmediate && string(immediate) != "true") || len(secret.Data["destination"]) != 0 ||
		secret.Immutable == nil || !*secret.Immutable {
		return nil, errors.New("the selected PostgreSQL import requires an immutable Secret, an exact backup ID and one recovery target")
	}
	point := &engine.PostgresRestorePoint{BackupID: string(id)}
	if hasTime {
		ts, err := time.Parse(time.RFC3339Nano, string(at))
		if err != nil {
			return nil, errors.New("the approved PostgreSQL target time must be RFC3339")
		}
		point.TargetTime = &ts
	}
	if err := point.Validate(RestoreSpecOf(db).TargetTime); err != nil {
		return nil, err
	}
	return point, nil
}

func restoreCredentials(ctx context.Context, reader client.Reader, secret *corev1.Secret) (s3.Credentials, error) {
	if secret == nil {
		return BackupCredentials(ctx, reader)
	}
	return BackupStore{}.Credentials(*secret), nil
}
