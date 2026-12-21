package drivers

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

const appImageFixtureSpec = `{
	"name":"fixture", "disable_edge_cache":false, "features":[],
	"unknown":{"x":false,"raw":[],"large":9007199254740993,"GIT":"unknown field remains untouched"},
	"envs":[{"key":"PASSWORD","type":"SECRET","value":"OPAQUE-SYNTHETIC-VALUE"}],
	"services":[{"name":"web","future":{"array":[],"flag":false},"image":{"registry_type":"GHCR","registry":"acme","repository":"web","tag":"old","future":9007199254740993}}],
	"workers":[{"name":"beat","instance_count":1,"image":{"registry_type":"GHCR","registry":"acme","repository":"beat","tag":"old","deploy_on_push":{"enabled":false}}},
	           {"name":"untouched","image":{"repository":"other","tag":"keep"}}],
	"jobs":[{"name":"seed","extra":[false]}]
}`

func mockAppImageResponse(spec, activeSpec string) string {
	return `{"app":{"id":"app-id","pending_deployment":null,"spec":` + spec +
		`,"active_deployment":{"id":"dep-id","phase":"ACTIVE","spec":` + activeSpec + `}}}`
}

func imageFixtureRequest() appImageUpdate {
	return appImageUpdate{AppID: "app-id", ActiveID: "dep-id", Targets: []appImageTarget{
		{Kind: "services", Name: "web", Expected: appImageSelector{RegistryType: "GHCR", Registry: "acme", Repository: "web", Tag: "old"}, Digest: "sha256:" + strings.Repeat("a", 64)},
		{Kind: "workers", Name: "beat", Expected: appImageSelector{RegistryType: "GHCR", Registry: "acme", Repository: "beat", Tag: "old"}, Digest: "sha256:" + strings.Repeat("b", 64)},
	}}
}

func imageFixtureObject(t *testing.T, body []byte) map[string]any {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	var out map[string]any
	if d.Decode(&out) != nil {
		t.Fatal("invalid synthetic spec")
	}
	return out
}

func TestPrepareAppImageSpecPreservesUntouchedFields(t *testing.T) {
	req := imageFixtureRequest()
	input := []byte(mockAppImageResponse(appImageFixtureSpec, appImageFixtureSpec))
	original := bytes.Clone(input)
	got, err := prepareAppImageSpec(input, req)
	if err != nil {
		t.Fatal(err)
	}
	want := imageFixtureObject(t, []byte(appImageFixtureSpec))
	for _, target := range req.Targets {
		image := want[target.Kind].([]any)[0].(map[string]any)["image"].(map[string]any)
		delete(image, "tag")
		image["digest"] = target.Digest
	}
	if !reflect.DeepEqual(imageFixtureObject(t, got), want) {
		t.Fatal("prepared spec differed outside the exact requested image selectors")
	}
	if !bytes.Equal(input, original) {
		t.Fatal("preparation mutated its input")
	}
}

func TestPrepareAppImageSpecRejectsIneligibleResponse(t *testing.T) {
	valid := mockAppImageResponse(appImageFixtureSpec, appImageFixtureSpec)
	for _, tc := range []struct{ name, body string }{
		{"wrong app", strings.Replace(valid, `"id":"app-id"`, `"id":"other"`, 1)},
		{"wrong active id", strings.Replace(valid, `"id":"dep-id"`, `"id":"stale"`, 1)},
		{"inactive", strings.Replace(valid, `"phase":"ACTIVE"`, `"phase":"ERROR"`, 1)},
		{"pending", strings.Replace(valid, `"pending_deployment":null`, `"pending_deployment":{"id":"pending"}`, 1)},
		{"in progress", strings.Replace(valid, `"pending_deployment":null`, `"in_progress_deployment":{"id":"running"}`, 1)},
		{"wrong desired selector", mockAppImageResponse(strings.Replace(appImageFixtureSpec, `"tag":"old"`, `"tag":"drift"`, 1), appImageFixtureSpec)},
		{"wrong active selector", mockAppImageResponse(appImageFixtureSpec, strings.Replace(appImageFixtureSpec, `"tag":"old"`, `"tag":"drift"`, 1))},
		{"missing service", strings.ReplaceAll(valid, `"name":"web"`, `"name":"missing"`)},
		{"duplicate across types", strings.ReplaceAll(valid, `"name":"beat"`, `"name":"web"`)},
		{"duplicate JSON key", strings.Replace(valid, `"tag":"old"`, `"tag":"old","tag":"old"`, 1)},
		{"case alias", strings.Replace(valid, `"tag":"old"`, `"tag":"old","TAG":"old"`, 1)},
		{"auto deploy enabled", strings.ReplaceAll(valid, `"enabled":false`, `"enabled":true`)},
		{"git-backed", strings.ReplaceAll(valid, `"name":"web"`, `"name":"web","git":{"branch":"main"}`)},
		{"redacted", strings.ReplaceAll(valid, "OPAQUE-SYNTHETIC-VALUE", "**********")},
		{"missing secret value", strings.ReplaceAll(valid, `,"value":"OPAQUE-SYNTHETIC-VALUE"`, "")},
		{"trailing document", valid + `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := prepareAppImageSpec([]byte(tc.body), imageFixtureRequest())
			if got != nil || !errors.Is(err, errAppImageSpec) || strings.Contains(err.Error(), "OPAQUE-SYNTHETIC-VALUE") {
				t.Fatal("ineligible input did not fail closed with a sanitized error")
			}
		})
	}
}

func TestPrepareAppImageSpecRejectsIneligibleRequest(t *testing.T) {
	input := []byte(mockAppImageResponse(appImageFixtureSpec, appImageFixtureSpec))
	for _, tc := range []struct {
		name string
		edit func(*appImageUpdate)
	}{
		{"mutable replacement", func(r *appImageUpdate) { r.Targets[0].Digest = "latest" }},
		{"duplicate target", func(r *appImageUpdate) { r.Targets = append(r.Targets, r.Targets[0]) }},
		{"missing targets", func(r *appImageUpdate) { r.Targets = nil }},
		{"wrong repository", func(r *appImageUpdate) { r.Targets[0].Expected.Repository = "other" }},
		{"wrong kind", func(r *appImageUpdate) { r.Targets[0].Kind = "jobs" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := imageFixtureRequest()
			tc.edit(&req)
			if got, err := prepareAppImageSpec(input, req); got != nil || !errors.Is(err, errAppImageSpec) {
				t.Fatal("invalid request accepted")
			}
		})
	}
}

func TestPrepareAppImageSpecRefusesLoneSelectorAliases(t *testing.T) {
	const priorDigest = "sha256:" + "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	for _, tc := range []struct{ name, spec string }{
		{"tag", strings.Replace(appImageFixtureSpec, `"tag":"old"`, `"TAG":"old"`, 1)},
		{"digest", strings.Replace(appImageFixtureSpec, `"tag":"old"`, `"DIGEST":"`+priorDigest+`"`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := imageFixtureRequest()
			if tc.name == "digest" {
				req.Targets[0].Expected.Tag = ""
				req.Targets[0].Expected.Digest = priorDigest
			}
			body := []byte(mockAppImageResponse(tc.spec, tc.spec))
			if got, err := prepareAppImageSpec(body, req); got != nil || !errors.Is(err, errAppImageSpec) {
				t.Fatal("lone noncanonical selector key accepted")
			}
		})
	}
}

func TestPrepareAppImageSpecReplacesExistingDigests(t *testing.T) {
	prior := "sha256:" + strings.Repeat("c", 64)
	spec := strings.ReplaceAll(appImageFixtureSpec, `"tag":"old"`, `"digest":"`+prior+`"`)
	req := imageFixtureRequest()
	for i := range req.Targets {
		req.Targets[i].Expected.Tag = ""
		req.Targets[i].Expected.Digest = prior
	}
	got, err := prepareAppImageSpec([]byte(mockAppImageResponse(spec, spec)), req)
	if err != nil {
		t.Fatal(err)
	}
	want := imageFixtureObject(t, []byte(spec))
	for _, target := range req.Targets {
		image := want[target.Kind].([]any)[0].(map[string]any)["image"].(map[string]any)
		image["digest"] = target.Digest
	}
	if !reflect.DeepEqual(imageFixtureObject(t, got), want) {
		t.Fatal("digest replacement changed unrelated spec content")
	}
}

func TestPrepareAppImageSpecRefusesNoncanonicalGuardKeys(t *testing.T) {
	valid := mockAppImageResponse(appImageFixtureSpec, appImageFixtureSpec)
	for _, tc := range []struct{ name, before, after string }{
		{"envelope", `"app":`, `"APP":`},
		{"app identity", `"id":"app-id"`, `"ID":"app-id"`},
		{"active phase", `"phase":"ACTIVE"`, `"PHASE":"ACTIVE"`},
		{"pending slot", `"pending_deployment":null`, `"PENDING_DEPLOYMENT":null`},
		{"spec components", `"jobs":`, `"JOBS":`},
		{"component identity", `"name":"web"`, `"NAME":"web"`},
		{"source guard", `"name":"web"`, `"name":"web","GIT":{"branch":"main"}`},
		{"dockerfile guard", `"name":"web"`, `"name":"web","DOCKERFILE_PATH":"Dockerfile"`},
		{"image push guard", `"deploy_on_push":`, `"DEPLOY_ON_PUSH":`},
		{"push enabled guard", `"enabled":false`, `"ENABLED":false`},
		{"secret env guard", `"envs":`, `"ENVS":`},
		{"secret type guard", `"type":"SECRET"`, `"TYPE":"SECRET"`},
		{"secret value guard", `"value":"OPAQUE-SYNTHETIC-VALUE"`, `"VALUE":"OPAQUE-SYNTHETIC-VALUE"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutated := strings.Replace(valid, tc.before, tc.after, 1)
			if mutated == valid {
				t.Fatal("guard alias fixture was not mutated")
			}
			if got, err := prepareAppImageSpec([]byte(mutated), imageFixtureRequest()); got != nil || !errors.Is(err, errAppImageSpec) {
				t.Fatal("lone noncanonical guard key accepted")
			}
		})
	}
}
