//go:build chart

package chart

import (
	"fmt"
	"strings"
	"testing"
)

func TestExactlyOneReplica(t *testing.T) {
	eachScenario(t, func(t *testing.T, objs []object) {
		sts := only(t, objs, "StatefulSet")
		if got := at(sts, "spec", "replicas"); got != 1 {
			t.Errorf("replicas = %v, want 1", got)
		}
		for _, o := range objs {
			switch kindOf(o) {
			case "Deployment", "DaemonSet", "ReplicaSet", "Job", "CronJob", "Pod":
				t.Errorf("a second workload is rendered: %s", kindOf(o))
			}
		}
	})
	// Not configurable: there is no value for it.
	for _, set := range []string{"replicas=2", "replicaCount=2"} {
		if out, err := helmTemplate("--values", minimal, "--set", set); err == nil || !strings.Contains(out, "not allowed") {
			t.Errorf("--set %s was accepted:\n%s", set, out)
		}
	}
}

func TestNoSecretIsRendered(t *testing.T) {
	eachScenario(t, func(t *testing.T, objs []object) {
		for _, o := range objs {
			if kindOf(o) == "Secret" {
				t.Errorf("the chart renders a Secret: %v", at(o, "metadata", "name"))
			}
		}
	})
}

func TestPodIsHardened(t *testing.T) {
	eachScenario(t, func(t *testing.T, objs []object) {
		pod := at(only(t, objs, "StatefulSet"), "spec", "template", "spec")
		for path, want := range map[string]any{
			"automountServiceAccountToken":        false,
			"securityContext.runAsNonRoot":        true,
			"securityContext.runAsUser":           65532,
			"securityContext.runAsGroup":          65532,
			"securityContext.fsGroup":             65532,
			"securityContext.fsGroupChangePolicy": "OnRootMismatch",
			"securityContext.seccompProfile.type": "RuntimeDefault",
			"terminationGracePeriodSeconds":       45,
		} {
			if got := at(pod, strings.Split(path, ".")...); got != want {
				t.Errorf("pod %s = %v, want %v", path, got, want)
			}
		}
		var containers []any
		for _, key := range []string{"containers", "initContainers", "ephemeralContainers"} {
			list, _ := at(pod, key).([]any)
			containers = append(containers, list...)
		}
		if len(containers) != 1 {
			t.Fatalf("%d containers, want 1", len(containers))
		}
		for _, c := range containers {
			sc := at(c, "securityContext")
			for path, want := range map[string]any{
				"allowPrivilegeEscalation": false,
				"readOnlyRootFilesystem":   true,
				"runAsNonRoot":             true,
				"seccompProfile.type":      "RuntimeDefault",
			} {
				if got := at(sc, strings.Split(path, ".")...); got != want {
					t.Errorf("container %s = %v, want %v", path, got, want)
				}
			}
			drop, _ := at(sc, "capabilities", "drop").([]any)
			if len(drop) != 1 || drop[0] != "ALL" {
				t.Errorf("capabilities.drop = %v, want [ALL]", drop)
			}
			if add := at(sc, "capabilities", "add"); add != nil {
				t.Errorf("capabilities.add = %v", add)
			}
			if limit := at(c, "resources", "limits", "cpu"); limit != nil && !strings.Contains(t.Name(), "everything") {
				t.Errorf("a CPU limit is set by default: %v", limit)
			}
			if at(c, "resources", "requests", "memory") == nil {
				t.Error("no memory request")
			}
			mounts := map[string]bool{}
			list, _ := at(c, "volumeMounts").([]any)
			for _, m := range list {
				path, _ := at(m, "mountPath").(string)
				mounts[path] = true
			}
			if !mounts["/data"] || !mounts["/tmp"] {
				t.Errorf("mounts = %v, want /data and /tmp", mounts)
			}
			for probe, path := range map[string]string{"startupProbe": "/healthz", "livenessProbe": "/healthz", "readinessProbe": "/readyz"} {
				if got := at(c, probe, "httpGet", "path"); got != path {
					t.Errorf("%s path = %v, want %s", probe, got, path)
				}
				if got := at(c, probe, "httpGet", "port"); got != "ops" {
					t.Errorf("%s port = %v, want ops", probe, got)
				}
			}
		}
	})
}

// Everything in volumeClaimTemplates is immutable after the first install,
// so nothing that changes between chart versions may be in it.
func TestVolumeClaimTemplateIsStable(t *testing.T) {
	eachScenario(t, func(t *testing.T, objs []object) {
		list, _ := at(only(t, objs, "StatefulSet"), "spec", "volumeClaimTemplates").([]any)
		if len(list) != 1 {
			t.Fatalf("%d volumeClaimTemplates, want 1", len(list))
		}
		meta, _ := at(list[0], "metadata").(map[string]any)
		if len(meta) != 1 || meta["name"] != "data" {
			t.Errorf("volumeClaimTemplate metadata = %v, want only name: data", meta)
		}
	})
}

func TestMissingRequiredValuesFail(t *testing.T) {
	required := []string{"publicUrl", "github.appId", "github.privateKey.existingSecret", "oidc.issuer", "oidc.clientId", "oidc.clientSecret.existingSecret"}
	out, err := helmTemplate()
	if err == nil {
		t.Fatal("the chart renders without any value")
	}
	for _, name := range required {
		if !strings.Contains(out, name+" (") {
			t.Errorf("the error does not name %s:\n%s", name, out)
		}
	}
	for _, name := range required {
		out, err := helmTemplate("--values", minimal, "--set-string", name+"=")
		if err == nil || !strings.Contains(out, "required values are missing") || !strings.Contains(out, name+" (") {
			t.Errorf("without %s: err = %v\n%s", name, err, out)
		}
	}
	for flag, name := range map[string]string{
		"httpRoute.enabled=true": "httpRoute.parentRefs",
		"ingress.enabled=true":   "ingress.host",
	} {
		out, err := helmTemplate("--values", minimal, "--set", flag)
		if err == nil || !strings.Contains(out, name+" (") {
			t.Errorf("--set %s without %s: err = %v\n%s", flag, name, err, out)
		}
	}
	if out, err := helmTemplate("--values", minimal, "--set", "unknownValue=1"); err == nil {
		t.Errorf("an unknown value was accepted:\n%s", out)
	}
}

// The pod gets the client secret or the client key, and never both.
func TestExactlyOneOIDCClientProof(t *testing.T) {
	const key = "oidc.clientKey.existingSecret=ghmirror-oidc-key"
	if out, err := helmTemplate("--values", minimal, "--set", key); err == nil || !strings.Contains(out, "set only one of") {
		t.Errorf("a secret and a key were accepted: err = %v\n%s", err, out)
	}
	for name, tt := range map[string]struct {
		args                          []string
		variable, file, secret, other string
	}{
		"secret": {nil, "GHM_OIDC_CLIENT_SECRET_FILE", "client-secret", "ghmirror-oidc", "GHM_OIDC_CLIENT_KEY_FILE"},
		"key": {
			[]string{"--set", "oidc.clientSecret.existingSecret=", "--set", key},
			"GHM_OIDC_CLIENT_KEY_FILE", "client-key.pem", "ghmirror-oidc-key", "GHM_OIDC_CLIENT_SECRET_FILE",
		},
	} {
		pod := at(only(t, render(t, append([]string{"--values", minimal}, tt.args...)...), "StatefulSet"), "spec", "template", "spec")
		containers, _ := at(pod, "containers").([]any)
		env := map[any]any{}
		vars, _ := at(containers[0], "env").([]any)
		for _, v := range vars {
			env[at(v, "name")] = at(v, "value")
		}
		if env[tt.variable] != "/etc/ghmirror/oidc/"+tt.file || env[tt.other] != nil {
			t.Errorf("%s: %s = %v, %s = %v", name, tt.variable, env[tt.variable], tt.other, env[tt.other])
		}
		volumes, _ := at(pod, "volumes").([]any)
		found := false
		for _, v := range volumes {
			if at(v, "name") != "oidc-client" {
				continue
			}
			items, _ := at(v, "secret", "items").([]any)
			found = at(v, "secret", "secretName") == tt.secret && len(items) == 1 && at(items[0], "path") == tt.file
		}
		if !found {
			t.Errorf("%s: no volume with %s from the Secret %s: %v", name, tt.file, tt.secret, volumes)
		}
	}
}

// The ops port is never reachable through a route to the mirror.
func TestRoutesOnlyReachTheHTTPService(t *testing.T) {
	objs := render(t, "--values", chartDir+"/ci/everything-values.yaml")
	if port := at(only(t, objs, "Ingress"), "spec", "rules"); !strings.Contains(strings.Join(flatten(port), " "), "http") {
		t.Errorf("ingress backend: %v", port)
	}
	for _, o := range objs {
		if kindOf(o) != "Ingress" && kindOf(o) != "HTTPRoute" {
			continue
		}
		for _, s := range flatten(o["spec"]) {
			if strings.HasSuffix(s, "-ops") || s == "9090" || s == "ops" {
				t.Errorf("%s refers to the ops Service or port: %s", kindOf(o), s)
			}
		}
	}
}

// flatten returns every scalar under v as text.
func flatten(v any) []string {
	switch x := v.(type) {
	case map[string]any:
		var out []string
		for _, e := range x {
			out = append(out, flatten(e)...)
		}
		return out
	case []any:
		var out []string
		for _, e := range x {
			out = append(out, flatten(e)...)
		}
		return out
	case nil:
		return nil
	default:
		return []string{fmt.Sprint(x)}
	}
}
