package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/kensac/merge-queue/internal/model"
	"github.com/kensac/merge-queue/internal/store"
)

func TestTheMemoryStoreRefusesAWriteBasedOnAStaleRead(t *testing.T) {
	ctx := context.Background()
	memory := store.NewMemory(nil)
	state, version, err := memory.Load(ctx)
	if err != nil || version != "" {
		t.Fatalf("version = %q, err = %v", version, err)
	}
	if _, err := memory.Save(ctx, state, version, "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := memory.Save(ctx, state, version, "second"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("err = %v", err)
	}
	state.NextBatch = 5
	if _, err := memory.Save(ctx, state, "1", "third"); err != nil {
		t.Fatal(err)
	}
	loaded, _, _ := memory.Load(ctx)
	if loaded.NextBatch != 5 {
		t.Fatalf("loaded = %+v", loaded)
	}
	if _, _, err := store.NewMemory(model.NewState()).Load(ctx); err != nil {
		t.Fatal(err)
	}
}
