package job

import (
	"slices"
	"testing"
)

// O log de start do worker lista QueueNames(); tem que bater com a config real.
func TestQueueNamesMatchesConfig(t *testing.T) {
	got := QueueNames()
	for _, q := range []string{"default", "ingest", "embed", "compile", "webhook"} {
		if !slices.Contains(got, q) {
			t.Errorf("fila %q ausente de QueueNames(): %v", q, got)
		}
	}
	if len(got) != len(workerQueues()) {
		t.Errorf("QueueNames()=%v diverge da config (%d filas)", got, len(workerQueues()))
	}
}
