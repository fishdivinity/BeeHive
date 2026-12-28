package read

import (
	"context"
	"errors"
	"testing"

	"github.com/fishdivinity/beehive/internal/payload"
)

type ciphertextModeCodec struct{}

func (ciphertextModeCodec) Info() payload.Info {
	return payload.Info{Mode: "ciphertext", EnvelopeVersion: 1}
}

func (ciphertextModeCodec) Decode([]byte) (payload.View, error) {
	return payload.View{}, payload.ErrUnsupportedMode
}

func (ciphertextModeCodec) Encode(payload.View) ([]byte, error) {
	return nil, payload.ErrUnsupportedMode
}

func (ciphertextModeCodec) FromFields(map[string]any) (payload.View, error) {
	return payload.View{}, payload.ErrUnsupportedMode
}

func TestServerAggregationGuardsRejectNonPlaintextMode(t *testing.T) {
	svc := New(nil, WithPayloadCodec(ciphertextModeCodec{}))
	ctx := context.Background()
	calls := []struct {
		name string
		run  func() error
	}{
		{"ListLedgers", func() error { _, err := svc.ListLedgers(ctx, "u1"); return err }},
		{"GetLedger", func() error { _, err := svc.GetLedger(ctx, "u1", "L1"); return err }},
		{"GetLedgerStats", func() error { _, err := svc.GetLedgerStats(ctx, "u1", "L1"); return err }},
		{"GetSummary", func() error { _, err := svc.GetSummary(ctx, "u1", "L1"); return err }},
		{"GetBudgetUsage", func() error { _, err := svc.GetBudgetUsage(ctx, "u1", "L1"); return err }},
		{"WorkspaceAnalytics", func() error {
			_, err := svc.WorkspaceAnalytics(ctx, "u1", AnalyticsFilter{})
			return err
		}},
		{"WorkspaceAccounts", func() error {
			_, err := svc.WorkspaceAccounts(ctx, "u1", WorkspaceListFilter{})
			return err
		}},
		{"WorkspaceTags", func() error {
			_, err := svc.WorkspaceTags(ctx, "u1", WorkspaceListFilter{})
			return err
		}},
		{"WorkspaceLedgerCounts", func() error {
			_, err := svc.WorkspaceLedgerCounts(ctx, "u1", LedgerCountsFilter{})
			return err
		}},
		{"NetWorthHistory", func() error {
			_, err := svc.NetWorthHistory(ctx, "u1", NetWorthFilter{})
			return err
		}},
		{"PrepareWorkspaceCSV", func() error {
			_, err := svc.PrepareWorkspaceCSV(ctx, "u1", WorkspaceTransactionFilter{}, CSVOptions{})
			return err
		}},
	}
	for _, tc := range calls {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run()
			if !errors.Is(err, payload.ErrEncryptedAggregationUnsupported) {
				t.Fatalf("%s error = %v, want ErrEncryptedAggregationUnsupported", tc.name, err)
			}
		})
	}
}

func TestDefaultReadCodecIsPlaintext(t *testing.T) {
	svc := New(nil)
	if got := svc.payloadCodec.Info().Mode; got != payload.ModePlaintext {
		t.Fatalf("default payload mode = %s, want plaintext", got)
	}
}
