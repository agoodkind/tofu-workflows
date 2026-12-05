package reconcile

import (
	"context"
	"errors"
	"testing"
)

const (
	publicationID    = "73-1"
	currentRevision  = "reviewed"
	nextRevision     = "next"
	testBaseline     = "baseline"
	publicationJobID = "29"
)

type publicationState struct {
	latest   *PublicationJob
	seen     bool
	posts    int
	id       string
	revision string
}

func (s *publicationState) LatestPublication(context.Context) (*PublicationJob, error) {
	return s.latest, nil
}

func (s *publicationState) HasPublication(context.Context, string) (bool, error) {
	return s.seen, nil
}

func (s *publicationState) SubmitPublication(
	_ context.Context,
	revision string,
	id string,
) (string, error) {
	s.posts++
	s.revision = revision
	s.id = id
	s.seen = true

	return publicationJobID, nil
}

func TestPublicationQueuesAtUnchangedPromotionAndDeduplicates(t *testing.T) {
	infrastructure := &state{
		current: currentRevision,
		jobs:    []Job{{Status: StatusCompleted, Commit: currentRevision}},
	}
	publications := &publicationState{}
	wait := func(context.Context) error { return errors.New("unexpected poll") }

	for range 2 {
		if err := Run(
			t.Context(),
			testBaseline,
			infrastructure,
			infrastructure,
			publications,
			publicationID,
			wait,
		); err != nil {
			t.Fatal(err)
		}
	}

	if publications.posts != 1 || publications.revision != currentRevision ||
		publications.id != publicationID {
		t.Fatalf("unexpected publication submissions: %+v", publications)
	}

	if infrastructure.posts != 0 || infrastructure.current != currentRevision {
		t.Fatalf("publication changed infrastructure promotion: %+v", infrastructure)
	}
}

func TestPublicationFailureBlocksBothKindsOfRun(t *testing.T) {
	infrastructure := &state{current: testBaseline, next: nextRevision}
	publications := &publicationState{
		latest: &PublicationJob{
			Revision: testBaseline,
			Result:   Job{ID: publicationJobID, Status: StatusFailed, Commit: testBaseline},
		},
	}
	wait := func(context.Context) error { return errors.New("unexpected poll") }

	for _, id := range []string{"", publicationID} {
		err := Run(
			t.Context(),
			testBaseline,
			infrastructure,
			infrastructure,
			publications,
			id,
			wait,
		)
		if !errors.Is(err, ErrReconcileApply) {
			t.Fatalf("run with publication %q returned %v, want blocked apply", id, err)
		}
	}

	if publications.posts != 0 || infrastructure.posts != 0 ||
		infrastructure.current != testBaseline {
		t.Fatal("queue advanced after a possibly failed apply")
	}
}

func TestPublicationWaitsBehindConfigChange(t *testing.T) {
	infrastructure := &state{current: testBaseline, next: nextRevision}
	publications := &publicationState{}
	polls := 0
	wait := func(context.Context) error {
		polls++
		if polls != 1 || infrastructure.posts != 1 || publications.posts != 0 {
			return errors.New("publication did not wait for the Configs job")
		}

		infrastructure.jobs = []Job{{Status: StatusCompleted, Commit: nextRevision}}

		return nil
	}
	if err := Run(
		t.Context(),
		testBaseline,
		infrastructure,
		infrastructure,
		publications,
		publicationID,
		wait,
	); err != nil {
		t.Fatal(err)
	}

	if polls != 1 || publications.posts != 1 || publications.revision != nextRevision {
		t.Fatalf("polls %d, publications %+v", polls, publications)
	}
}
