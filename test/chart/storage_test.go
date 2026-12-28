//go:build chart

package chart

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// claims returns the rendered PersistentVolumeClaims and the name of the
// claim the pod mounts at /data.
func claims(t *testing.T, objs []object) (rendered []object, mounted string) {
	t.Helper()
	for _, o := range objs {
		if kindOf(o) == "PersistentVolumeClaim" {
			rendered = append(rendered, o)
		}
	}
	sts := only(t, objs, "StatefulSet")
	if at(sts, "spec", "volumeClaimTemplates") != nil {
		t.Error("volumeClaimTemplates are immutable: a volume in them cannot grow")
	}
	volumes, _ := at(sts, "spec", "template", "spec", "volumes").([]any)
	for _, v := range volumes {
		if at(v, "name") == "data" {
			mounted, _ = at(v, "persistentVolumeClaim", "claimName").(string)
		}
	}
	return rendered, mounted
}

// The chart's own claim follows persistence.size under one name, and Helm
// never deletes it.
func TestAcceptance_GrowableVolume(t *testing.T) {
	for _, size := range []string{"50Gi", "100Gi"} {
		rendered, mounted := claims(t, render(t, "--values", minimal, "--set", "persistence.size="+size))
		if len(rendered) != 1 {
			t.Fatalf("%d claims, want 1", len(rendered))
		}
		pvc := rendered[0]
		if name := at(pvc, "metadata", "name"); name != "data-ghmirror-0" || mounted != name {
			t.Errorf("claim %v, mounted %q, want data-ghmirror-0 for both", name, mounted)
		}
		if got := at(pvc, "spec", "resources", "requests", "storage"); got != size {
			t.Errorf("requested storage = %v, want %s", got, size)
		}
		if got := at(pvc, "metadata", "annotations", "helm.sh/resource-policy"); got != "keep" {
			t.Errorf("helm.sh/resource-policy = %v, want keep", got)
		}
		if class, ok := at(pvc, "spec").(map[string]any)["storageClassName"]; ok {
			t.Errorf("storageClassName = %v by default; an empty one turns the cluster default off", class)
		}
	}
	rendered, mounted := claims(t, render(t, everything...))
	if len(rendered) != 2 || at(rendered[0], "spec", "storageClassName") != "fast-ssd" || mounted != "data-mirror-0" {
		t.Errorf("everything: claims %v, mounted %q", rendered, mounted)
	}
}

// The LFS objects are on the data volume unless they get one of their own:
// a claim Helm never deletes, or an existing one.
func TestLFSVolume(t *testing.T) {
	const dedicated = "lfs.enabled=true,lfs.persistence.enabled=true"
	for name, tt := range map[string]struct {
		set, mounted string
		claims       int
		env          map[string]string
	}{
		"off":              {"lfs.persistence.enabled=true,lfs.maxTotal=1GiB", "", 1, nil},
		"data volume":      {"lfs.enabled=true,lfs.maxObject=1GiB", "", 1, map[string]string{"GHM_LFS": "true", "GHM_LFS_MAX_OBJECT": "1GiB"}},
		"dedicated volume": {dedicated + ",lfs.maxTotal=9GiB,lfs.minFree=5%", "ghmirror-lfs", 2, map[string]string{"GHM_LFS": "true", "GHM_LFS_DIR": "/lfs", "GHM_LFS_MAX_TOTAL": "9GiB", "GHM_LFS_MIN_FREE": "5%"}},
		"existing claim":   {dedicated + ",lfs.persistence.existingClaim=big", "big", 1, map[string]string{"GHM_LFS": "true", "GHM_LFS_DIR": "/lfs"}},
	} {
		objs := render(t, "--values", minimal, "--set", tt.set, "--set", "prometheusRule.enabled=true")
		rendered, _ := claims(t, objs)
		if len(rendered) != tt.claims {
			t.Errorf("%s: %d claims, want %d", name, len(rendered), tt.claims)
		}
		if tt.claims == 2 && (at(rendered[1], "metadata", "name") != tt.mounted || at(rendered[1], "metadata", "annotations", "helm.sh/resource-policy") != "keep" ||
			at(rendered[1], "spec", "resources", "requests", "storage") != "100Gi") {
			t.Errorf("%s: claim %v", name, rendered[1])
		}
		pod := at(only(t, objs, "StatefulSet"), "spec", "template", "spec")
		claim, path, env := "", "", map[string]string{}
		volumes, _ := at(pod, "volumes").([]any)
		for _, v := range volumes {
			if at(v, "name") == "lfs" {
				claim, _ = at(v, "persistentVolumeClaim", "claimName").(string)
			}
		}
		containers, _ := at(pod, "containers").([]any)
		mounts, _ := at(containers[0], "volumeMounts").([]any)
		for _, m := range mounts {
			if at(m, "name") == "lfs" {
				path, _ = at(m, "mountPath").(string)
			}
		}
		vars, _ := at(containers[0], "env").([]any)
		for _, v := range vars {
			if key, _ := at(v, "name").(string); strings.HasPrefix(key, "GHM_LFS") {
				env[key], _ = at(v, "value").(string)
			}
		}
		if claim != tt.mounted || (path == "/lfs") != (tt.mounted != "") {
			t.Errorf("%s: claim %q at %q, want %q", name, claim, path, tt.mounted)
		}
		if !maps.Equal(env, tt.env) {
			t.Errorf("%s: environment %v, want %v", name, env, tt.env)
		}
		rule := strings.Join(flatten(only(t, objs, "PrometheusRule")), " ")
		if watched := strings.Contains(rule, "GhmirrorLfsVolumeNearlyFull"); watched != (tt.mounted != "") ||
			(watched && !strings.Contains(rule, fmt.Sprintf("persistentvolumeclaim=%q", tt.mounted))) {
			t.Errorf("%s: the alert on the LFS volume does not follow it", name)
		}
	}
}

// With persistence.existingClaim the pod mounts that claim, the alert
// watches it, and the chart makes none.
func TestExistingClaim(t *testing.T) {
	objs := render(t, "--values", chartDir+"/ci/existing-claim-values.yaml", "--set", "prometheusRule.enabled=true")
	rendered, mounted := claims(t, objs)
	if len(rendered) != 0 || mounted != "mirror-data" {
		t.Errorf("claims %v, mounted %q, want none and mirror-data", rendered, mounted)
	}
	if rule := strings.Join(flatten(only(t, objs, "PrometheusRule")), " "); !strings.Contains(rule, `persistentvolumeclaim="mirror-data"`) {
		t.Error("GhmirrorVolumeNearlyFull does not watch the existing claim")
	}
}

// An installation of chart 0.1.0 is refused before anything is applied,
// until its StatefulSet is gone and its claim is marked to be kept.
func TestAcceptance_VolumeHandover(t *testing.T) {
	const (
		stsPath = "/apis/apps/v1/namespaces/ghmirror/statefulsets/ghmirror"
		pvcPath = "/api/v1/namespaces/ghmirror/persistentvolumeclaims/data-ghmirror-0"
	)
	// What Helm asks of an object before it takes it over, and the mark.
	owner := object{"meta.helm.sh/release-name": "ghmirror", "meta.helm.sh/release-namespace": "ghmirror", "helm.sh/resource-policy": "keep"}
	managed := object{"app.kubernetes.io/managed-by": "Helm"}
	oldSet := object{"apiVersion": "apps/v1", "kind": "StatefulSet", "metadata": object{"name": "ghmirror"}, "spec": object{"volumeClaimTemplates": []any{object{"metadata": object{"name": "data"}}}}}
	newSet := object{"apiVersion": "apps/v1", "kind": "StatefulSet", "metadata": object{"name": "ghmirror", "labels": managed, "annotations": owner}, "spec": object{"replicas": 1}}
	oldClaim := object{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": object{"name": "data-ghmirror-0"}}
	keptClaim := object{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": object{"name": "data-ghmirror-0", "labels": managed, "annotations": owner}}
	existing := []string{"--set", "persistence.existingClaim=data-ghmirror-0"}
	for name, tt := range map[string]struct {
		live map[string]object
		args []string
		want string // in the error; empty: it renders
	}{
		"nothing installed":                {nil, nil, ""},
		"0.1.0":                            {map[string]object{stsPath: oldSet, pvcPath: oldClaim}, nil, "StatefulSet ghmirror was made by chart 0.1.0"},
		"0.1.0, only the claim marked":     {map[string]object{stsPath: oldSet, pvcPath: keptClaim}, nil, "StatefulSet ghmirror was made by chart 0.1.0"},
		"0.1.0, only the StatefulSet gone": {map[string]object{pvcPath: oldClaim}, nil, "PersistentVolumeClaim data-ghmirror-0 exists without"},
		"migrated":                         {map[string]object{pvcPath: keptClaim}, nil, ""},
		"upgraded":                         {map[string]object{stsPath: newSet, pvcPath: keptClaim}, nil, ""},
		"0.1.0, existingClaim":             {map[string]object{stsPath: oldSet, pvcPath: oldClaim}, existing, "StatefulSet ghmirror was made by chart 0.1.0"},
		"migrated to existingClaim":        {map[string]object{pvcPath: oldClaim}, existing, ""},
	} {
		t.Run(name, func(t *testing.T) {
			args := append([]string{"--values", minimal, "--dry-run=server", "--disable-openapi-validation", "--kubeconfig", fakeCluster(t, tt.live)}, tt.args...)
			out, err := helmTemplate(args...)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("refused: %v\n%s", err, out)
				}
				return
			}
			if err == nil || !strings.Contains(out, tt.want) || !strings.Contains(out, "#upgrading-from-010") {
				t.Errorf("err = %v, want one with %q and the README section:\n%s", err, tt.want, out)
			}
		})
	}
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readme), "\n### Upgrading from 0.1.0\n") {
		t.Error("README.md has no section `Upgrading from 0.1.0`, which the chart's errors refer to")
	}
}

// fakeCluster serves the objects at their API paths, as much of a
// Kubernetes API as Helm's `lookup` asks, and returns a kubeconfig for it.
func fakeCluster(t *testing.T, live map[string]object) string {
	t.Helper()
	resource := func(name, kind string) object {
		return object{"name": name, "kind": kind, "namespaced": true, "verbs": []string{"get"}}
	}
	answers := map[string]object{
		"/version": {"major": "1", "minor": "37", "gitVersion": "v1.37.0"},
		"/api":     {"kind": "APIVersions", "versions": []string{"v1"}},
		"/apis": {"kind": "APIGroupList", "apiVersion": "v1", "groups": []any{object{
			"name":             "apps",
			"versions":         []any{object{"groupVersion": "apps/v1", "version": "v1"}},
			"preferredVersion": object{"groupVersion": "apps/v1", "version": "v1"},
		}}},
		"/api/v1": {"kind": "APIResourceList", "groupVersion": "v1", "resources": []any{
			resource("persistentvolumeclaims", "PersistentVolumeClaim"), resource("services", "Service"), resource("serviceaccounts", "ServiceAccount"),
		}},
		"/apis/apps/v1": {"kind": "APIResourceList", "groupVersion": "apps/v1", "resources": []any{resource("statefulsets", "StatefulSet")}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body, ok := answers[r.URL.Path]
		if !ok {
			body, ok = live[r.URL.Path]
		}
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			body = object{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": "NotFound", "code": http.StatusNotFound}
		}
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("answer %s: %v", r.URL.Path, err)
		}
	}))
	t.Cleanup(server.Close)
	path := filepath.Join(t.TempDir(), "kubeconfig")
	config := fmt.Sprintf(`{"apiVersion": "v1", "kind": "Config", "current-context": "fake",
"clusters": [{"name": "fake", "cluster": {"server": %q}}],
"contexts": [{"name": "fake", "context": {"cluster": "fake", "user": "fake"}}],
"users": [{"name": "fake", "user": {}}]}`, server.URL)
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
