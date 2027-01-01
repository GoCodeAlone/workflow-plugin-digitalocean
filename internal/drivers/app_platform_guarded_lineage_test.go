package drivers

import (
	"encoding/json"
	"testing"
)

func TestGuardedDeploymentLineageOptionalStrictShape(t *testing.T) {
	const id = "12345678-1111-4444-8888-123456789abc"
	const previous = "12345678-2222-4444-8888-123456789abc"
	for _, tc := range []struct {
		name, extra string
		valid       bool
	}{
		{"absent", "", true},
		{"exact", `,"previous_deployment_id":"` + previous + `","phase_last_updated_at":"2026-01-01T01:02:03.4+01:00"`, true},
		{"self", `,"previous_deployment_id":"` + id + `"`, false},
		{"empty", `,"previous_deployment_id":""`, false},
		{"null", `,"previous_deployment_id":null`, false},
		{"invalid_id", `,"previous_deployment_id":"RAW-CANARY"`, false},
		{"aliased_predecessor", `,"PREVIOUS_DEPLOYMENT_ID":"` + previous + `"`, false},
		{"duplicate_predecessor", `,"previous_deployment_id":"` + previous + `","previous_deployment_id":"` + previous + `"`, false},
		{"zero_timestamp", `,"phase_last_updated_at":"0001-01-01T00:00:00Z"`, false},
		{"invalid_timestamp", `,"phase_last_updated_at":"RAW-CANARY"`, false},
		{"overprecision", `,"phase_last_updated_at":"2026-01-01T00:00:00.1234567891Z"`, false},
		{"invalid_offset", `,"phase_last_updated_at":"2026-01-01T00:00:00+24:00"`, false},
		{"aliased_timestamp", `,"PHASE_LAST_UPDATED_AT":"2026-01-01T00:00:00Z"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := guardedDeploymentLineage(json.RawMessage(`{"id":"`+id+`"`+tc.extra+`}`), id)
			if (err == nil) != tc.valid {
				t.Fatal("unexpected lineage authority classification")
			}
			if !tc.valid {
				if got.ID != "" || got.PreviousDeploymentID != "" || got.PhaseLastUpdatedAt != nil {
					t.Fatal("refused lineage leaked partial evidence")
				}
				return
			}
			if got.ID != id {
				t.Fatal("lineage lost exact identity")
			}
			if tc.name == "absent" && (got.PreviousDeploymentID != "" || got.PhaseLastUpdatedAt != nil) {
				t.Fatal("absent evidence invented")
			}
			if tc.name == "exact" && (got.PreviousDeploymentID != previous || got.PhaseLastUpdatedAt == nil ||
				got.PhaseLastUpdatedAt.Format("2006-01-02T15:04:05.999999999Z07:00") != "2026-01-01T00:02:03.4Z") {
				t.Fatal("exact lineage evidence altered")
			}
		})
	}
}
