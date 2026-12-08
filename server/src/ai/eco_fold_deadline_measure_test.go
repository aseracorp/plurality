package ai

import (
	"strings"
	"testing"

	"github.com/azukaar/plurality/src/utils"
)

// The gate's measure must be the size of the prefix the summariser would
// actually replay, not the size of the conversation's history. durableFold's
// rows carry Compacted for everything an earlier fold archived, and the replay
// skips those rows (SentViewTokens) — so a measure that counted them would only
// ever grow, the gate would never re-open, and a single timeout would silence the
// summariser for the life of the process.
func TestFoldGateMeasureIgnoresAlreadyCompactedRows(t *testing.T) {
	body := strings.Repeat("row content that costs a measurable number of chars. ", 200)
	live := utils.Message{Role: "user", Content: utils.NewTextContent(body)}
	archived := utils.Message{Role: "user", Content: utils.NewTextContent(body)}
	archived.Compacted = true

	alone := SentViewTokens([]utils.Message{live})
	withArchived := SentViewTokens([]utils.Message{live, archived})
	if alone <= 0 {
		t.Fatalf("SentViewTokens measured a live row as %d tokens", alone)
	}
	if withArchived != alone {
		t.Fatalf("the gate's measure counts compacted rows (%d with, %d without): after a few folds it would "+
			"exceed every recorded miss and the summariser would never be tried again", withArchived, alone)
	}
}
