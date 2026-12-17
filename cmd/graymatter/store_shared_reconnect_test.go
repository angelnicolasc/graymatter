package main

import (
	"context"
	"errors"
	netrpc "net/rpc"
	"testing"

	"github.com/angelnicolasc/graymatter/pkg/memory"
)

type lostSharedWrite struct {
	*fakeStore
	writes int
}

func (s *lostSharedWrite) PutShared(context.Context, string) error {
	s.writes++
	return netrpc.ErrShutdown
}

func TestPutSharedDoesNotReplayAnUnacknowledgedWrite(t *testing.T) {
	original := &lostSharedWrite{fakeStore: &fakeStore{}}
	replacement := &lostSharedWrite{fakeStore: &fakeStore{}}
	reopens := 0
	store := newReconnectingStoreAt(original, func() (cliStore, error) {
		reopens++
		return replacement, nil
	})
	defer store.Close()
	err := store.PutShared(context.Background(), "A shared convention.")
	if !errors.Is(err, memory.ErrMutationOutcomeUnknown) || original.writes != 1 || reopens != 0 || replacement.writes != 0 {
		t.Fatalf("err=%v original writes=%d reopens=%d replacement writes=%d", err, original.writes, reopens, replacement.writes)
	}
}
