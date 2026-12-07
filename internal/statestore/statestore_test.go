package statestore_test

import (
	"context"
	"errors"
	"testing"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/statestore"
)

func TestTheMemoryStoreRefusesAWriteBasedOnAStaleRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	memory := statestore.NewMemory(nil)
	state, version, err := memory.Load(ctx)
	if err != nil || version != "" {
		t.Fatalf("version = %q, err = %v", version, err)
	}
	if _, err := memory.Save(ctx, state, version, "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := memory.Save(ctx, state, version, "second"); !errors.Is(err, statestore.ErrConflict) {
		t.Fatalf("err = %v", err)
	}
	state.NextBatchID = 5
	if _, err := memory.Save(ctx, state, "1", "third"); err != nil {
		t.Fatal(err)
	}
	loaded, _, _ := memory.Load(ctx)
	if loaded.NextBatchID != 5 {
		t.Fatalf("loaded = %+v", loaded)
	}
	if _, _, err := statestore.NewMemory(domain.NewState()).Load(ctx); err != nil {
		t.Fatal(err)
	}
}
