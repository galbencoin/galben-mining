// A logger must not change the job.

package mining

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"galben.org/node/internal/identity"
	"galben.org/node/internal/protocol"
)

func TestBuildLogging(t *testing.T) {
	f := newJobs(protocol.BlockRules{})
	pay := identity.DeriveAddress(f.key.PublicKey())
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	want := must(f.build()).Challenge()
	for _, logger := range []*slog.Logger{nil, logger} {
		if j := must(BuildWithLogger(f.v, f.pool, f.key.PublicKey(), pay, nil, f.now, logger)); j.Challenge() != want {
			t.Fatal("different job")
		}
	}
	if got := logs.String(); strings.Count(got, `"[mining] Job built","height":1,"transactions":2`) != 1 {
		t.Fatal(got)
	}
}
