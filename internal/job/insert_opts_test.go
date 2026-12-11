package job

import (
	"slices"
	"testing"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// O River recusa o insert quando UniqueOpts.ByState não traz estes quatro
// estados. O erro só aparece como WARN no enqueue — o job simplesmente nunca
// existe (caso real: extract_facts sem "pending" nunca rodou).
func TestUniqueByStateHasRiverRequiredStates(t *testing.T) {
	required := []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending,
		rivertype.JobStateRunning, rivertype.JobStateScheduled,
	}
	all := map[string]river.JobArgsWithInsertOpts{
		"webhook_event":            WebhookEventArgs{},
		"webhook_delivery":         WebhookDeliveryArgs{},
		"build_user_profile":       BuildUserProfileArgs{},
		"schedule_profile_rebuild": ScheduleProfileRebuildArgs{},
		"extract_facts":            ExtractFactsArgs{},
		"schedule_compile":         ScheduleCompileArgs{},
		"compile_org":              CompileOrgArgs{},
		"embed_batch":              EmbedBatchArgs{},
		"extract_entities":         ExtractEntitiesArgs{},
		"ingest":                   IngestArgs{},
	}
	for name, a := range all {
		st := a.InsertOpts().UniqueOpts.ByState
		if len(st) == 0 {
			continue // default do River já é válido
		}
		for _, r := range required {
			if !slices.Contains(st, r) {
				t.Errorf("%s: UniqueOpts.ByState sem %q — o River recusa o insert", name, r)
			}
		}
	}
}
