package releasecdi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

func object(api, kind, ns, name, uid, rv string, spec map[string]any) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	o.SetAPIVersion(api)
	o.SetKind(kind)
	o.SetNamespace(ns)
	o.SetName(name)
	o.SetUID(types.UID(uid))
	o.SetResourceVersion(rv)
	return o
}

func controller(obj, owner *unstructured.Unstructured) {
	obj.SetOwnerReferences([]metav1.OwnerReference{*metav1.NewControllerRef(owner, owner.GroupVersionKind())})
}

func TestCapture(t *testing.T) {
	for _, tt := range []struct {
		name, fault, wantErr string
		clone                bool
		project              bool
		beforeCreate         bool
		waitForBinding       bool
	}{
		{name: "fast cluster image import"},
		{name: "default cross namespace clone", clone: true},
		{name: "same namespace clone", clone: true, project: true},
		{name: "PVC clone", fault: "PVC clone", clone: true},
		{name: "unpinned import policy", fault: "unpinned", wantErr: "trusted digest-pinned", beforeCreate: true},
		{name: "wrong manifest import", fault: "manifest", wantErr: "fixture must use the expected", beforeCreate: true},
		{name: "wrong import source digest", fault: "digest", wantErr: "import chain differs"},
		{name: "wrong import source repository", fault: "repository", wantErr: "import chain differs"},
		{name: "wrong import DataVolume reference", fault: "DV digest", wantErr: "import chain differs"},
		{name: "wrong clone policy namespace", fault: "pin namespace", wantErr: "trusted backing object", clone: true, beforeCreate: true},
		{name: "missing clone backing UID pin", fault: "missing pin UID", wantErr: "trusted backing object and UID", clone: true, beforeCreate: true},
		{name: "snapshot replaced before watch", fault: "replaced before watch", wantErr: "backing object identity differs", clone: true, beforeCreate: true},
		{name: "same-name snapshot replacement during capture", fault: "replaced during capture", wantErr: "backing object identity differs", clone: true},
		{name: "wrong clone DataSource", fault: "DV clone", wantErr: "does not reference the fixture image DataSource", clone: true},
		{name: "wrong clone snapshot name", fault: "snapshot name", wantErr: "clone backing object differs", clone: true},
		{name: "wrong clone backing kind", fault: "clone kind", wantErr: "clone backing object differs", clone: true},
		{name: "wrong clone API group", fault: "clone group", wantErr: "clone backing object differs", clone: true},
		{name: "wrong cluster", fault: "cluster", wantErr: "namespace UID differs", beforeCreate: true},
		{name: "cluster changed", fault: "cluster changed", wantErr: "namespace UID differs"},
		{name: "paginated list", fault: "page", wantErr: "complete baseline", beforeCreate: true},
		{name: "missing cursor", fault: "cursor", wantErr: "complete baseline", beforeCreate: true},
		{name: "existing claim", fault: "existing claim", wantErr: "baseline contains an existing fixture", beforeCreate: true},
		{name: "expired watch", fault: "expired", wantErr: "watch interrupted"},
		{name: "disconnected watch", fault: "closed", wantErr: "watch interrupted"},
		{name: "prior source", fault: "stale", wantErr: "existed in watch baseline"},
		{name: "source only seen at deletion", fault: "deleted", wantErr: "missing initial ADDED"},
		{name: "wrong clone namespace", fault: "namespace", wantErr: "PVC does not reference", clone: true},
		{name: "wrong clone owner", fault: "clone owner", wantErr: "source owner differs", clone: true},
		{name: "missing PVC UID", fault: "UID", wantErr: "watch event lacks native identity"},
		{name: "unrelated event limit", fault: "limit", wantErr: "watch exceeded event limit"},
		{name: "creation alone", fault: "pending", wantErr: "watch interrupted before completion"},
		{name: "failed population", fault: "failed", wantErr: "population failed"},
		{name: "replaced DataVolume at completion", fault: "replaced DV", wantErr: "identity or source changed"},
		{name: "unpinned source at completion", fault: "changed source", wantErr: "identity or source changed"},
		{name: "DataVolume completed against another claim", fault: "other claim", wantErr: "does not identify the created PVC"},
		{name: "same-name bound claim replacement", fault: "replaced PVC", wantErr: "identity, owner or source changed", clone: true},
		{name: "PVC lost after population", fault: "lost", wantErr: "not bound to a volume"},
		{name: "PVC bound without a volume name", fault: "no volume", wantErr: "not bound to a volume"},
		{name: "import binds after DataVolume success", waitForBinding: true},
		{name: "binding watch changes PVC UID", fault: "binding UID", wantErr: "identity, owner or source changed", waitForBinding: true},
		{name: "binding watch changes PVC owner", fault: "binding owner", wantErr: "identity, owner or source changed", waitForBinding: true},
		{name: "binding watch changes PVC reference", fault: "binding ref", wantErr: "identity, owner or source changed", waitForBinding: true},
		{name: "binding watch changes PVC legacy reference", fault: "binding legacy", wantErr: "identity, owner or source changed", waitForBinding: true},
		{name: "binding watch changes clone source namespace", fault: "binding namespace", wantErr: "identity, owner or source changed", clone: true, waitForBinding: true},
		{name: "binding watch sets an empty clone namespace annotation", fault: "binding empty annotation", wantErr: "identity, owner or source changed", clone: true, project: true, waitForBinding: true},
		{name: "binding watch sets an empty clone reference namespace", fault: "binding empty ref namespace", wantErr: "identity, owner or source changed", clone: true, project: true, waitForBinding: true},
		{name: "binding watch disconnects", fault: "binding closed", wantErr: "watch interrupted before binding", waitForBinding: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			claimNS, claimName := "bedrock-images", "smoke-import"
			srcNS := "bedrock-images"
			srcKind, srcResource, srcName := "VolumeImportSource", "volumeimportsources", "volume-import-source-dv-uid"
			fixturePath := "/apis/" + bedrock + "/clusterimages"
			pinned := "example.test/synthetic@sha256:" + strings.Repeat("a", 64)
			wrong := "example.test/synthetic@sha256:" + strings.Repeat("b", 64)
			expected := ExpectedSource{ImportReference: pinned}
			manifestRef := "example.test/synthetic:v1@sha256:" + strings.Repeat("a", 64)
			if tt.fault == "manifest" {
				manifestRef = wrong
			}
			fixture := object(bedrock, "ClusterImage", "", "smoke", "", "", map[string]any{
				"source": map[string]any{"registry": map[string]any{"image": manifestRef}},
			})
			dvSpec := map[string]any{"source": map[string]any{"registry": map[string]any{"url": "docker://" + manifestRef}}}
			sourceSpec := map[string]any{"registry": map[string]any{"url": "docker://" + pinned}}
			if tt.clone {
				claimNS, claimName = "project-a", "smoke-root"
				srcKind, srcResource, srcName = "VolumeCloneSource", "volumeclonesources", "volume-clone-source-dv-uid"
				fixturePath = "/apis/" + bedrock + "/namespaces/project-a/virtualmachines"
				image := map[string]any{"name": "smoke"}
				if tt.project {
					srcNS = claimNS
					image["scope"] = "project"
				}
				fixture = object(bedrock, "VirtualMachine", "project-a", "smoke", "", "", map[string]any{
					"image": image,
				})
				sourceSpec = map[string]any{"apiGroup": "snapshot.storage.k8s.io", "kind": "VolumeSnapshot", "name": "smoke-snapshot"}
				expected = ExpectedSource{Clone: CloneSource{
					Namespace: srcNS, Kind: "VolumeSnapshot", Name: "smoke-snapshot", UID: "backing-uid",
				}}
				dvSpec = map[string]any{"sourceRef": map[string]any{"kind": "DataSource", "name": "smoke", "namespace": srcNS}}
			}
			switch tt.fault {
			case "unpinned":
				expected.ImportReference = "example.test/synthetic:v1"
			case "digest":
				sourceSpec["registry"] = map[string]any{"url": "docker://" + wrong}
			case "repository":
				sourceSpec["registry"] = map[string]any{"url": "docker://" + strings.Replace(pinned, "synthetic", "other", 1)}
			case "DV digest":
				dvSpec["source"] = map[string]any{"registry": map[string]any{"url": "docker://" + wrong}}
			case "pin namespace":
				expected.Clone.Namespace = "other-project"
			case "missing pin UID":
				expected.Clone.UID = ""
			case "DV clone":
				dvSpec["sourceRef"].(map[string]any)["name"] = "other-image"
			case "snapshot name":
				sourceSpec["name"] = "other-snapshot"
			case "clone kind", "PVC clone":
				sourceSpec["kind"] = "PersistentVolumeClaim"
				delete(sourceSpec, "apiGroup")
				if tt.fault == "PVC clone" {
					expected.Clone.Kind = "PersistentVolumeClaim"
				}
			case "clone group":
				sourceSpec["apiGroup"] = "other.example.test"
			}
			backingAPI, backingCollection := "snapshot.storage.k8s.io/v1", "volumesnapshots"
			backingBase := "/apis/" + backingAPI
			if expected.Clone.Kind == "PersistentVolumeClaim" {
				backingAPI, backingCollection, backingBase = "v1", "persistentvolumeclaims", "/api/v1"
			}
			backingPath := backingBase + "/namespaces/" + srcNS + "/" + backingCollection + "/" + expected.Clone.Name
			created := fixture.DeepCopy()
			created.SetUID("fixture-uid")
			created.SetResourceVersion("fixture-created")
			dv := object(cdi, "DataVolume", claimNS, claimName, "dv-uid", "dv-created", dvSpec)
			pvc := object("v1", "PersistentVolumeClaim", claimNS, claimName, "pvc-uid", "claim-created", map[string]any{
				"dataSourceRef": map[string]any{"apiGroup": cdiGroup, "kind": srcKind, "name": srcName},
				"dataSource":    map[string]any{"apiGroup": cdiGroup, "kind": srcKind, "name": srcName},
			})
			src := object(cdi, srcKind, srcNS, srcName, "source-uid", "source-created", map[string]any{"source": sourceSpec})
			controller(dv, created)
			controller(pvc, dv)
			if srcNS != claimNS {
				sourceNS, owner := "bedrock-images", claimNS+"/"+claimName
				if tt.fault == "namespace" {
					sourceNS = claimNS
				}
				if tt.fault == "clone owner" {
					owner = claimNS + "/another-root"
				}
				pvc.SetAnnotations(map[string]string{cdiGroup + "/dataSourceNamespace": sourceNS})
				src.SetAnnotations(map[string]string{cdiGroup + "/ownedByDataVolume": owner})
			} else {
				controller(src, dv)
			}
			if tt.fault == "UID" {
				pvc.SetUID("")
			}
			succeeded := dv.DeepCopy()
			succeeded.SetResourceVersion("dv-succeeded")
			succeeded.Object["status"] = map[string]any{"phase": "Succeeded", "claimName": claimName}
			bound := pvc.DeepCopy()
			bound.SetResourceVersion("claim-bound")
			bound.Object["status"] = map[string]any{"phase": "Bound"}
			bound.Object["spec"].(map[string]any)["volumeName"] = "bound-volume"
			pendingClaim := pvc.DeepCopy()
			pendingClaim.SetResourceVersion("claim-pending")
			pendingClaim.Object["status"] = map[string]any{"phase": "Pending"}
			interimClaim := pendingClaim.DeepCopy()
			interimClaim.SetResourceVersion("claim-updated")
			switch tt.fault {
			case "failed":
				succeeded.Object["status"] = map[string]any{"phase": "Failed", "claimName": claimName}
			case "replaced DV":
				succeeded.SetUID("replacement-dv-uid")
			case "changed source":
				succeeded.Object["spec"] = map[string]any{"source": map[string]any{"registry": map[string]any{"url": "docker://" + wrong}}}
			case "other claim":
				succeeded.Object["status"] = map[string]any{"phase": "Succeeded", "claimName": "other-claim"}
			case "replaced PVC":
				bound.SetUID("replacement-pvc-uid")
			case "lost":
				bound.Object["status"] = map[string]any{"phase": "Lost"}
			case "no volume":
				delete(bound.Object["spec"].(map[string]any), "volumeName")
			case "binding UID":
				interimClaim.SetUID("replacement-pvc-uid")
			case "binding owner":
				other := dv.DeepCopy()
				other.SetUID("replacement-dv-uid")
				controller(interimClaim, other)
			case "binding ref", "binding legacy":
				ref := "dataSourceRef"
				if tt.fault == "binding legacy" {
					ref = "dataSource"
				}
				interimClaim.Object["spec"].(map[string]any)[ref].(map[string]any)["name"] = "other-source"
			case "binding namespace":
				interimClaim.SetAnnotations(nil)
			case "binding empty annotation":
				interimClaim.SetAnnotations(map[string]string{cdiGroup + "/dataSourceNamespace": ""})
			case "binding empty ref namespace":
				spec := interimClaim.Object["spec"].(map[string]any)
				delete(spec, "dataSource")
				spec["dataSourceRef"].(map[string]any)["namespace"] = ""
			}
			claimCollection := "/api/v1/namespaces/" + claimNS + "/persistentvolumeclaims"
			streams := map[string]struct {
				obj      *unstructured.Unstructured
				selector string
				cursor   string
			}{
				"/apis/" + cdi + "/namespaces/" + claimNS + "/datavolumes": {dv, "metadata.name=" + claimName, "dv-baseline"},
				claimCollection: {pvc, "metadata.name=" + claimName, "claim-baseline"},
				"/apis/" + cdi + "/namespaces/" + srcNS + "/" + srcResource: {src, "", "source-baseline"},
			}
			var clusterReads, backingReads, claimReads, watches, bindingWatches, creates atomic.Int32
			var completionSent atomic.Bool
			fixtureCreated := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				write := json.NewEncoder(w).Encode
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/namespaces/kube-system":
					reads := clusterReads.Add(1)
					uid := "cluster-uid"
					if tt.fault == "cluster" || (tt.fault == "cluster changed" && reads > 1) {
						uid = "different-cluster"
					}
					_ = write(object("v1", "Namespace", "", "kube-system", uid, "cluster-rv", nil))
					return
				case backingPath:
					if !tt.clone || r.Method != http.MethodGet {
						t.Errorf("unexpected backing object request: %s %s", r.Method, r.URL)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					reads := backingReads.Add(1)
					if (reads == 1 && (watches.Load() != 0 || creates.Load() != 0)) ||
						(reads == 2 && claimReads.Load() != 1) || reads > 2 {
						t.Error("backing UID reads did not bracket capture")
					}
					uid := "backing-uid"
					if tt.fault == "replaced before watch" || (tt.fault == "replaced during capture" && reads == 2) {
						uid = "replacement-uid"
					}
					_ = write(object(backingAPI, expected.Clone.Kind, srcNS, expected.Clone.Name, uid, "backing-rv", nil))
					return
				case claimCollection + "/" + claimName:
					if r.Method != http.MethodGet || r.URL.RawQuery != "" || !completionSent.Load() || claimReads.Add(1) != 1 {
						t.Error("PVC read must follow the DataVolume completion event")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if tt.waitForBinding {
						_ = write(pendingClaim)
					} else {
						_ = write(bound)
					}
					return
				case fixturePath:
					if r.Method != http.MethodPost || watches.Load() != 3 || creates.Add(1) != 1 {
						t.Error("fixture created before all three watches were established")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					close(fixtureCreated)
					_ = write(created)
					return
				}
				s, ok := streams[r.URL.Path]
				q := r.URL.Query()
				if !ok || q.Get("fieldSelector") != s.selector || r.Method != http.MethodGet {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if q.Get("watch") != "true" {
					meta := map[string]string{"resourceVersion": s.cursor}
					items := []*unstructured.Unstructured{}
					switch {
					case tt.fault == "cursor":
						delete(meta, "resourceVersion")
					case tt.fault == "page":
						meta["continue"] = "next"
					case tt.fault == "stale" && s.obj == src, tt.fault == "existing claim" && s.obj == pvc:
						items = append(items, s.obj)
					}
					_ = write(map[string]any{"apiVersion": s.obj.GetAPIVersion(), "kind": s.obj.GetKind() + "List",
						"metadata": meta, "items": items})
					return
				}
				event := func(kind string, obj *unstructured.Unstructured) {
					_ = write(map[string]any{"type": kind, "object": obj})
				}
				if s.obj == pvc && tt.waitForBinding && q.Get("resourceVersion") == pendingClaim.GetResourceVersion() {
					if claimReads.Load() != 1 || bindingWatches.Add(1) != 1 {
						t.Error("binding watch must follow the post-Succeeded Pending read")
					}
					w.(http.Flusher).Flush()
					if tt.fault != "binding closed" {
						// A later valid event must not hide an invalid Pending update.
						event("MODIFIED", interimClaim)
						event("MODIFIED", bound)
					}
					return
				}
				if q.Get("resourceVersion") != s.cursor {
					t.Errorf("watch did not use list resourceVersion: %s", r.URL)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				watches.Add(1)
				w.(http.Flusher).Flush()
				select {
				case <-fixtureCreated:
				case <-r.Context().Done():
					return
				}
				if s.obj == src {
					switch tt.fault {
					case "expired":
						_ = write(map[string]any{"type": "ERROR", "object": metav1.Status{
							TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
							Status:   "Failure", Code: 410, Reason: metav1.StatusReasonExpired,
						}})
						return
					case "closed":
						return
					case "deleted":
						event("DELETED", src)
						return
					case "limit":
						for range maxRecords {
							other := src.DeepCopy()
							other.SetName("other")
							event("MODIFIED", other)
						}
						return
					}
				}
				event("ADDED", s.obj)
				if s.obj == dv {
					pending := dv.DeepCopy()
					pending.SetResourceVersion("dv-pending")
					pending.Object["status"] = map[string]any{"phase": "Pending"}
					event("MODIFIED", pending)
					if tt.fault != "pending" {
						completionSent.Store(true)
						event("MODIFIED", succeeded)
					}
				}
				if s.obj == src {
					gone := src.DeepCopy()
					gone.SetResourceVersion("source-deleted")
					event("DELETED", gone)
				}
			}))
			defer server.Close()
			client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			got, proof, err := Capture(ctx, client, "cluster-uid", fixture, expected)
			if (bindingWatches.Load() == 1) != tt.waitForBinding {
				t.Fatalf("unexpected binding watch count: %d", bindingWatches.Load())
			}
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || proof != nil {
					t.Fatalf("got evidence %v and error %v, want only %q", proof, err, tt.wantErr)
				}
				if tt.beforeCreate && (got != nil || creates.Load() != 0) {
					t.Fatalf("unexpected fixture create: object %v, count %d", got, creates.Load())
				}
				if !tt.beforeCreate && (got == nil || got.GetUID() != "fixture-uid" || creates.Load() != 1) {
					t.Fatalf("fixture UID unavailable for cleanup: object %v, count %d", got, creates.Load())
				}
				return
			}
			if err != nil || got.GetUID() != "fixture-uid" || clusterReads.Load() != 2 || claimReads.Load() != 1 {
				t.Fatalf("capture: %v, fixture: %v, cluster reads: %d", err, got, clusterReads.Load())
			}
			if (tt.clone && backingReads.Load() != 2) || (!tt.clone && backingReads.Load() != 0) {
				t.Fatalf("unexpected backing reads: %d", backingReads.Load())
			}
			raw, err := json.Marshal(proof)
			if err != nil {
				t.Fatal(err)
			}
			var decoded struct {
				DataVolume, Claim, Source, DataVolumeSucceeded Record
				Scope                                          string
				BoundClaim                                     json.RawMessage
			}
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			if decoded.Scope != "observed-selection-and-population" {
				t.Fatalf("unexpected evidence scope: %q", decoded.Scope)
			}
			for i, record := range []Record{decoded.DataVolume, decoded.Claim, decoded.Source, decoded.DataVolumeSucceeded} {
				want := []*unstructured.Unstructured{dv, pvc, src, succeeded}[i]
				cursor := []string{"dv-baseline", "claim-baseline", "source-baseline", "dv-baseline"}[i]
				event := []string{"ADDED", "ADDED", "ADDED", "MODIFIED"}[i]
				wantJSON, err := json.Marshal(want)
				if err != nil || string(record.Event.Object.Raw) != string(wantJSON) ||
					record.Event.Type != event || record.ListResourceVersion != cursor {
					t.Fatalf("native %s event or list anchor was lost: %s", want.GetKind(), raw)
				}
			}
			wantBound, err := json.Marshal(bound)
			if err != nil || string(decoded.BoundClaim) != string(wantBound) {
				t.Fatalf("native bound PVC was lost: %s", raw)
			}
		})
	}
}
