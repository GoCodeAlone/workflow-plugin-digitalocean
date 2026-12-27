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

func TestPrepareAppImageSpecDeployOnPush(t *testing.T) {
	// Vary the second selected component after the service has qualified.
	const original = `,"deploy_on_push":{"enabled":false}`
	for _, tc := range []struct {
		name, slot string
		valid      bool
	}{
		{"absent", "", true},
		{"null", `null`, true},
		{"false", `{"enabled": false }`, true},
		{"opaque_extension", `{ "future": {"enabled":true,"value":"\u0061"}, "enabled" : false }`, true},
		{"missing_enabled", `{}`, false},
		{"nested_only", `{"future":{"enabled":false}}`, false},
		{"null_enabled", `{"enabled":null}`, false},
		{"true", `{"enabled":true}`, false},
		{"string", `{"enabled":"false"}`, false},
		{"number", `{"enabled":0}`, false},
		{"array", `{"enabled":[false]}`, false},
		{"object", `{"enabled":{}}`, false},
		{"duplicate", `{"enabled":false,"en\u0061bled":false}`, false},
		{"alias", `{"ENABLED":false}`, false},
		{"scalar_slot", `false`, false},
		{"array_slot", `[{"enabled":false}]`, false},
	} {
		for _, side := range []string{"desired", "active"} {
			t.Run(side+"/"+tc.name, func(t *testing.T) {
				slot := tc.slot
				if slot != "" {
					slot = `,"deploy_on_push":` + slot
				}
				variant := strings.Replace(appImageFixtureSpec, original, slot, 1)
				if !json.Valid([]byte(variant)) || variant == appImageFixtureSpec {
					t.Fatal("invalid deploy_on_push fixture")
				}
				desired, active := appImageFixtureSpec, appImageFixtureSpec
				if side == "desired" {
					desired = variant
				} else {
					active = variant
				}
				input := []byte(mockAppImageResponse(desired, active))
				before := bytes.Clone(input)
				req := imageFixtureRequest()
				got, err := prepareAppImageSpec(input, req)
				if !bytes.Equal(input, before) {
					t.Fatal("preparation mutated the response")
				}
				if !tc.valid {
					if got != nil || err != errAppImageSpec {
						t.Fatal("ambiguous or enabled automatic deployment did not refuse atomically")
					}
					return
				}
				want := desired
				for _, target := range req.Targets {
					want = strings.Replace(want, `"tag":"old"`, `"digest":"`+target.Digest+`"`, 1)
				}
				if err != nil || string(got) != want {
					t.Fatal("eligible deployment settings refused or changed")
				}
			})
		}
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

func TestPrepareAppImageSpecExactSelectorBytes(t *testing.T) {
	req := imageFixtureRequest()
	prior := "sha256:" + strings.Repeat("c", 64)
	req.Targets[1].Expected.Tag = ""
	req.Targets[1].Expected.Digest = prior
	// Identical selector bytes also occur in unrelated unknown and sibling
	// objects. Both selected components are second in desired, first in active.
	const prefix = `{
	"z": { "image": { "tag" : "o\u006cd" }, "future": [1.200e+5, 9007199254740993, "<&>\/\u0061", "雪"] },
	"workers" : [{"name":"other-worker","image":{"tag":"old"}}, {"image" : {
			"registry":"acme", "repository":"beat", "registry_type":"GHCR", "\u0064igest"   :
		`
	const middle = `  , "extension": {"tag":"old"} }, "name":"beat"}],
	"services":[{"image":{"tag" : "o\u006cd"},"name":"other-web"},
		{"name":"web", "image":{"registry_type":"GHCR", "registry":"acme", "repository":"web", `
	const suffix = `, "future":{"tag" : "o\u006cd"}}}],
	"envs":[{"value":"OPAQUE-\u0053YNTHETIC","type":"SECRET"}], "a": []
}`
	desired := prefix + `"` + prior + `"` + middle + `"tag" : "o\u006cd"` + suffix
	want := prefix + `"` + req.Targets[1].Digest + `"` + middle + `"digest" : "` + req.Targets[0].Digest + `"` + suffix
	active := `{"services":[{"name":"web","image":{"repository":"web","registry_type":"GHCR","registry":"acme","tag":"old"}},{"name":"other-web"}],
		"workers":[{"name":"beat","image":{"repository":"beat","registry_type":"GHCR","registry":"acme","digest":"` + prior + `"}},{"name":"other-worker"}]}`
	input := []byte(mockAppImageResponse(" \n"+desired+"\t", active))
	before := bytes.Clone(input)
	got, err := prepareAppImageSpec(input, req)
	if err != nil || !bytes.Equal(got, []byte(want)) || !bytes.Equal(input, before) {
		t.Fatal("target offsets or bytes outside selected tokens changed")
	}
	got[0] = '!'
	if !bytes.Equal(input, before) {
		t.Fatal("prepared output aliases its input")
	}
	// The second target must still veto all edits when its desired or
	// reordered active identity drifts after the first target qualified.
	for _, side := range []string{"desired", "active"} {
		for _, pair := range []struct{ old, new string }{
			{`"repository":"beat"`, `"repository":"other"`},
			{prior, "sha256:" + strings.Repeat("e", 64)},
			{prior + `"`, prior + `","di\u0067est":"` + prior + `"`},
		} {
			d, a := desired, active
			if side == "desired" {
				d = strings.Replace(d, pair.old, pair.new, 1)
			} else {
				a = strings.Replace(a, pair.old, pair.new, 1)
			}
			bad := []byte(mockAppImageResponse(d, a))
			if !json.Valid(bad) || (d == desired && a == active) {
				t.Fatal("stale second target fixture")
			}
			saved := bytes.Clone(bad)
			if partial, err := prepareAppImageSpec(bad, req); err != errAppImageSpec || partial != nil || !bytes.Equal(bad, saved) {
				t.Fatal("second target refusal was not atomic")
			}
		}
	}
}

func TestPrepareAppImageSpecRawSelectors(t *testing.T) {
	prior := "sha256:" + strings.Repeat("c", 64)
	for _, field := range []string{"tag", "digest"} {
		req := imageFixtureRequest()
		req.Targets = req.Targets[:1]
		selected, other := `"tag":"old"`, "digest"
		if field == "digest" {
			req.Targets[0].Expected.Tag = ""
			req.Targets[0].Expected.Digest = prior
			selected, other = `"digest":"`+prior+`"`, "tag"
		}
		spec := strings.Replace(appImageFixtureSpec, `"tag":"old"`, selected, 1)
		t.Run(field+"/omitted_companion", func(t *testing.T) {
			want := strings.Replace(spec, selected, `"digest":"`+req.Targets[0].Digest+`"`, 1)
			if got, err := prepareAppImageSpec([]byte(mockAppImageResponse(spec, spec)), req); err != nil || string(got) != want {
				t.Fatal("valid single selector did not preserve exact sibling bytes")
			}
		})
		for _, side := range []string{"desired", "active"} {
			refuse := func(name, bad string) {
				t.Run(field+"/"+side+"/"+name, func(t *testing.T) {
					if bad == spec || !json.Valid([]byte(bad)) {
						t.Fatal("invalid raw mutation fixture")
					}
					desired, active := spec, spec
					if side == "desired" {
						desired = bad
					} else {
						active = bad
					}
					if got, err := prepareAppImageSpec([]byte(mockAppImageResponse(desired, active)), req); got != nil || err != errAppImageSpec {
						t.Fatal("ambiguous raw selector did not produce a fixed refusal")
					}
				})
			}
			refuse("missing", strings.Replace(spec, selected+",", "", 1))
			for _, value := range []struct{ name, raw string }{
				{"null", "null"}, {"empty", `""`}, {"number", "1"}, {"bool", "true"}, {"array", "[]"}, {"object", "{}"},
			} {
				refuse("selected_"+value.name, strings.Replace(spec, selected, `"`+field+`":`+value.raw, 1))
				refuse("companion_"+value.name, strings.Replace(spec, selected, selected+`,"`+other+`":`+value.raw, 1))
			}
			companion := `"old"`
			if other == "digest" {
				companion = `"` + prior + `"`
			}
			refuse("both", strings.Replace(spec, selected, selected+`,"`+other+`":`+companion, 1))
			for _, key := range []string{`"registry":"acme"`, `"registry_type":"GHCR"`, `"repository":"web"`} {
				name, _, _ := strings.Cut(key, ":")
				for _, raw := range []string{"null", `""`, "42"} {
					refuse(name+"_"+raw, strings.Replace(spec, key, name+":"+raw, 1))
				}
				refuse(name+"_missing", strings.Replace(spec, key+",", "", 1))
			}
		}
	}
}

func TestPrepareAppImageSpecSameRepository(t *testing.T) {
	for _, tc := range []struct {
		name, kind, registry, repo string
		valid                      bool
	}{
		{"hub", "DOCKER_HUB", "owner", "web", true},
		{"implicit_docr", "DOCR", "", "web", true},
		{"unsupported", "OTHER", "owner", "web", false},
		{"missing_ghcr", "GHCR", "", "web", false},
		{"missing_hub", "DOCKER_HUB", "", "web", false},
		{"explicit_docr", "DOCR", "owner", "web", false},
		{"nested_namespace", "GHCR", "owner/path", "web", false},
		{"nested_repository", "GHCR", "owner", "nested/web", false},
		{"tag_in_repository", "GHCR", "owner", "web:old", false},
		{"digest_in_repository", "DOCR", "", "web@sha256:old", false},
		{"noncanonical", "GHCR", "owner", "Web", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := imageFixtureRequest()
			req.Targets = req.Targets[:1]
			req.Targets[0].Expected = appImageSelector{RegistryType: tc.kind, Registry: tc.registry, Repository: tc.repo, Tag: "old"}
			registry := ""
			if tc.registry != "" {
				registry = `"registry":"` + tc.registry + `",`
			}
			spec := `{"services":[{"name":"web","image":{"registry_type":"` + tc.kind + `",` + registry + `"repository":"` + tc.repo + `","tag":"old"}}]}`
			if !json.Valid([]byte(spec)) {
				t.Fatal("invalid registry fixture")
			}
			got, err := prepareAppImageSpec([]byte(mockAppImageResponse(spec, spec)), req)
			if !tc.valid {
				if err != errAppImageSpec || got != nil {
					t.Fatal("invalid but matching repository accepted")
				}
				return
			}
			if err != nil || string(got) != strings.Replace(spec, `"tag":"old"`, `"digest":"`+req.Targets[0].Digest+`"`, 1) {
				t.Fatal("valid immutable identity refused or changed")
			}
			if tc.kind == "DOCR" {
				for _, raw := range []string{"null", `""`, "false"} {
					bad := strings.Replace(spec, `"repository"`, `"registry":`+raw+`,"repository"`, 1)
					for _, response := range []string{mockAppImageResponse(bad, spec), mockAppImageResponse(spec, bad)} {
						if got, err := prepareAppImageSpec([]byte(response), req); err != errAppImageSpec || got != nil {
							t.Fatal("explicit invalid DOCR registry accepted")
						}
					}
				}
			}
		})
	}
}

func TestPrepareAppImageSpecRejectsEmbeddedDigestTag(t *testing.T) {
	req := imageFixtureRequest()
	req.Targets = req.Targets[:1]
	tag := "old@sha256:" + strings.Repeat("a", 64)
	req.Targets[0].Expected.Tag = tag
	desired := strings.Replace(appImageFixtureSpec, `"tag":"old"`, `"tag":"`+tag+`"`, 1)
	active := strings.Replace(desired, "@", `\u0040`, 1)
	if desired == appImageFixtureSpec || active == desired || !json.Valid([]byte(active)) {
		t.Fatal("invalid matching-tag fixture")
	}
	if got, err := prepareAppImageSpec([]byte(mockAppImageResponse(desired, active)), req); got != nil || err != errAppImageSpec {
		t.Fatal("accepted matching desired, active and requested tag containing @")
	}
}

func TestPrepareAppImageSpecIdentityEscapes(t *testing.T) {
	// The opaque member intentionally contains an isolated escape. It must
	// never participate in identity comparison or be normalized on output.
	spec := func(name, tag string) string {
		return `{"opaque":{"name":"\ud800","tag":"\udc00"},"services":[{"name":"` + name + `","image":{"registry_type":"GHCR","registry":"acme","repository":"web","tag":"` + tag + `"}}]}`
	}
	for _, tc := range []struct {
		name, desired, active, decoded string
		valid                          bool
	}{
		{"distinct_high", `\ud800`, `\uDBFF`, "\uFFFD", false},
		{"distinct_low", `\udc00`, `\uDFFF`, "\uFFFD", false},
		{"only_desired", `\uD800`, `\ufffd`, "\uFFFD", false},
		{"only_active", `\ufffd`, `\uDC00`, "\uFFFD", false},
		{"interrupted", `\uD800x\uDC00`, `\ufffdx\ufffd`, "\uFFFDx\uFFFD", false},
		{"wrong_order", `\uDC00\uD800`, `\ufffd\ufffd`, "\uFFFD\uFFFD", false},
		{"paired", `\uD83D\ude80`, "🚀", "🚀", true},
		{"literal_replacement", `\uFFFD`, "�", "\uFFFD", true},
		{"paired_and_literal", `\uD83D\uDE80\uFFFD`, "🚀�", "🚀\uFFFD", true},
		{"escaped_backslash", `\\ud800\ufffd`, `\u005cud800�`, "\\ud800\uFFFD", true},
		{"ordinary", `\u0061`, "a", "a", true},
	} {
		for _, field := range []string{"name", "tag"} {
			t.Run(field+"/"+tc.name, func(t *testing.T) {
				req := imageFixtureRequest()
				req.Targets = req.Targets[:1]
				desiredName, activeName, desiredTag, activeTag := "web", "web", "old", "old"
				if field == "name" {
					desiredName, activeName = "web"+tc.desired, "web"+tc.active
					req.Targets[0].Name = "web" + tc.decoded
				} else {
					desiredTag, activeTag = "old"+tc.desired, "old"+tc.active
					req.Targets[0].Expected.Tag = "old" + tc.decoded
				}
				desired, active := spec(desiredName, desiredTag), spec(activeName, activeTag)
				body := []byte(mockAppImageResponse(desired, active))
				if !json.Valid(body) {
					t.Fatal("invalid escape fixture")
				}
				got, err := prepareAppImageSpec(body, req)
				if !tc.valid {
					if got != nil || err != errAppImageSpec {
						t.Fatal("isolated surrogate matched a replacement character")
					}
					return
				}
				want := strings.Replace(desired, `"tag":"`+desiredTag+`"`, `"digest":"`+req.Targets[0].Digest+`"`, 1)
				if err != nil || string(got) != want {
					t.Fatal("well-formed identity or unrelated bytes changed")
				}
			})
		}
	}
	for _, id := range []string{"app-id", "dep-id"} {
		t.Run(id, func(t *testing.T) {
			req := imageFixtureRequest()
			if id == "app-id" {
				req.AppID = id + "\uFFFD"
			} else {
				req.ActiveID = id + "\uFFFD"
			}
			body := mockAppImageResponse(appImageFixtureSpec, appImageFixtureSpec)
			paired := strings.Replace(body, id, id+`\ufffd`, 1)
			if got, err := prepareAppImageSpec([]byte(paired), req); err != nil || got == nil {
				t.Fatal("literal replacement character in ID refused")
			}
			bad := strings.Replace(body, id, id+`\ud800`, 1)
			if got, err := prepareAppImageSpec([]byte(bad), req); got != nil || err != errAppImageSpec {
				t.Fatal("ambiguous ID accepted")
			}
		})
	}
}
