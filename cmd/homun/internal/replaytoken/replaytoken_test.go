package replaytoken_test

import (
	"strings"
	"testing"

	"github.com/ironpark/homun/cmd/homun/internal/replaytoken"
)

func TestParse_MaxInt64CountOverflow(t *testing.T) {
	const tokStr = "v1:00000000:9223372036854775807:0000000000000000:"
	tok := replaytoken.Parse(tokStr, replaytoken.ParseOptions{MaxChoices: 0})
	if tok.Status != replaytoken.StatusCorruptV1 {
		t.Fatalf("Status = %v, want StatusCorruptV1 (reason=%q)", tok.Status, tok.Reason)
	}
	wantSub := "choice count 9223372036854775807 exceeds payload byte length 0"
	if !strings.Contains(tok.Reason, wantSub) {
		t.Fatalf("Reason = %q, want substring %q", tok.Reason, wantSub)
	}
}
