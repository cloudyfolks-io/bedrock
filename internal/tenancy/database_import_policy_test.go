package tenancy

import (
	"context"
	"strings"
	"testing"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestOnlyAnAdministratorCanChangeTheDatabaseImportMarker(t *testing.T) {
	admin, cfg := startEnv(t)
	ctx := context.Background()
	const rbacName = "database-import-writer"
	const tenant = "t-acme"
	const username = "system:serviceaccount:t-acme:database-api"
	mustCreate(t, admin,
		namespaceNamed(tenant, map[string]string{commonv1.LabelTenant: "acme"}),
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: rbacName}, Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{databasev1.GroupVersion.Group}, Resources: []string{"databases"}, Verbs: []string{"create", "get", "update"},
		}}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: rbacName},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: rbacName},
			Subjects: []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: username}},
		},
	)
	actor := actingAs(t, cfg, username, "system:authenticated")
	database := &databasev1.Database{
		ObjectMeta: metav1.ObjectMeta{Name: "orders", Namespace: tenant, Annotations: map[string]string{
			databasev1.DatabaseImportMarker: "true", databasev1.DatabaseImportSource: "databases/orders",
		}},
		Spec: databasev1.DatabaseSpec{Engine: "postgresql", Version: "17", Class: "micro", StorageGi: 20},
	}
	// Exercise a successful probe before the policy takes effect.
	if err := denyCreate(admin, admin, database)(); err != nil {
		t.Fatalf("create before installing the database import policy: %v", err)
	}
	applyFile(t, admin, manifestPath("86-tenancy", "91-database-import-policy.yaml"))
	if err := eventuallyForbidden(t, denyCreate(admin, actor, database)); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "database import marker") {
		t.Fatalf("a database service account could set the import marker: %v", err)
	}
	ordinary := database.DeepCopy()
	ordinary.Name = "ordinary"
	delete(ordinary.Annotations, databasev1.DatabaseImportMarker)
	mustCreate(t, actor, ordinary)
	mustCreate(t, admin, database)
	delete(database.Annotations, databasev1.DatabaseImportMarker)
	if err := actor.Update(ctx, database); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "database import marker") {
		t.Fatalf("a database service account could remove the import marker: %v", err)
	}
}
