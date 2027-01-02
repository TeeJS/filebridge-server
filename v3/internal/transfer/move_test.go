package transfer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// held writes a file that is already at the destination and returns the move of it.
func held(t *testing.T, w *Writer, from, to, content string) MoveSpec {
	t.Helper()
	if err := w.Root.MkdirAll(filepath.ToSlash(filepath.Dir(from)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := w.Root.WriteFile(from, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := w.Root.Stat(from)
	if err != nil {
		t.Fatal(err)
	}
	return MoveSpec{RunID: "run-1", RootID: "test", From: from, To: to, Size: info.Size(), Modified: info.ModTime()}
}

func missing(t *testing.T, w *Writer, name string) {
	t.Helper()
	if _, err := w.Root.Lstat(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s should not exist: %v", name, err)
	}
}

func TestMoveGivesAHeldFileItsNewPlace(t *testing.T) {
	w, _, j := setup(t)
	spec := held(t, w, "056 Rewards/December/helmet.zip", "Cyberpunk/Helmet/helmet.zip", "helmet")
	spec.ModifiedAt = time.Date(2026, 12, 3, 4, 5, 6, 0, time.UTC)
	result, err := w.Move(context.Background(), spec)
	if err != nil || result.Bytes != 6 {
		t.Fatal(result, err)
	}
	assertContents(t, w.Root, "Cyberpunk/Helmet/helmet.zip", "helmet")
	missing(t, w, "056 Rewards/December/helmet.zip")
	info, _ := w.Root.Stat("Cyberpunk/Helmet/helmet.zip")
	if !info.ModTime().Equal(spec.ModifiedAt) {
		t.Fatalf("time %v, want the source's %v", info.ModTime(), spec.ModifiedAt)
	}
	if item := j.items[result.IntentID]; item.State != "cleaned" || item.Outcome != "moved" || item.From != spec.From || item.RelativePath != spec.To {
		t.Fatalf("unexpected final intent: %+v", item)
	}
	if files, _ := os.ReadDir(filepath.Join(w.Root.Name(), "Cyberpunk", "Helmet")); len(files) != 1 {
		t.Fatalf("unexpected extra files: %v", files)
	}
}

func TestMoveLeavesAFileThatChangedSinceThePreview(t *testing.T) {
	for name, change := range map[string]func(*MoveSpec){
		"size": func(spec *MoveSpec) { spec.Size++ },
		"time": func(spec *MoveSpec) { spec.Modified = spec.Modified.Add(-time.Hour) },
	} {
		t.Run(name, func(t *testing.T) {
			w, _, j := setup(t)
			spec := held(t, w, "056 Rewards/helmet.zip", "Cyberpunk/helmet.zip", "helmet")
			change(&spec)
			if _, err := w.Move(context.Background(), spec); err == nil {
				t.Fatal("a changed file was moved")
			}
			assertContents(t, w.Root, "056 Rewards/helmet.zip", "helmet")
			missing(t, w, "Cyberpunk/helmet.zip")
			if len(j.items) != 0 {
				t.Fatalf("nothing was started, yet the journal has %+v", j.items)
			}
		})
	}
}

func TestMoveNeverReplacesAFile(t *testing.T) {
	w, _, _ := setup(t)
	spec := held(t, w, "056 Rewards/helmet.zip", "Cyberpunk/helmet.zip", "helmet")
	held(t, w, "Cyberpunk/helmet.zip", "", "somebody's own")
	if _, err := w.Move(context.Background(), spec); err == nil {
		t.Fatal("an existing file was replaced")
	}
	assertContents(t, w.Root, "056 Rewards/helmet.zip", "helmet")
	assertContents(t, w.Root, "Cyberpunk/helmet.zip", "somebody's own")
}

func TestMoveThatTheDiskRefusesLeavesTheFile(t *testing.T) {
	w, _, j := setup(t)
	w.link = func(*os.Root, string, string) error { return errors.New("cross-device link") }
	spec := held(t, w, "056 Rewards/helmet.zip", "Cyberpunk/helmet.zip", "helmet")
	result, err := w.Move(context.Background(), spec)
	if err == nil {
		t.Fatal("expected the refusal")
	}
	assertContents(t, w.Root, "056 Rewards/helmet.zip", "helmet")
	missing(t, w, "Cyberpunk/helmet.zip")
	if item := j.items[result.IntentID]; item.State != "cleaned" || item.Outcome != "interrupted" {
		t.Fatalf("unexpected final intent: %+v", item)
	}
	if pending, _ := j.Pending(context.Background()); len(pending) != 0 {
		t.Fatalf("nothing is left to recover, yet %+v", pending)
	}
}

func TestMoveIsRefusedBeforeItStarts(t *testing.T) {
	w, _, _ := setup(t)
	spec := held(t, w, "056 Rewards/helmet.zip", "Cyberpunk/helmet.zip", "helmet")
	spec.BeforePublish = func(context.Context) error { return errors.New("the job changed") }
	if _, err := w.Move(context.Background(), spec); !errors.Is(err, ErrPublishRefused) {
		t.Fatal(err)
	}
	assertContents(t, w.Root, "056 Rewards/helmet.zip", "helmet")
	missing(t, w, "Cyberpunk/helmet.zip")
}

func TestMoveStaysInsideTheRoot(t *testing.T) {
	w, _, _ := setup(t)
	spec := held(t, w, "056 Rewards/helmet.zip", "../helmet.zip", "helmet")
	if _, err := w.Move(context.Background(), spec); err == nil {
		t.Fatal("a move out of the root was accepted")
	}
	spec.From, spec.To = "../other/helmet.zip", "Cyberpunk/helmet.zip"
	if _, err := w.Move(context.Background(), spec); err == nil {
		t.Fatal("a move from outside the root was accepted")
	}
	assertContents(t, w.Root, "056 Rewards/helmet.zip", "helmet")
}

// A stop between giving the new name and removing the old one leaves one file with
// two names. Recovery finishes the move; it never leaves the file with no name.
func TestRecoveryFinishesAMoveThatWasInterrupted(t *testing.T) {
	started := func(t *testing.T, w *Writer, j *testJournal) Intent {
		t.Helper()
		held(t, w, "056 Rewards/helmet.zip", "", "helmet")
		if err := w.Root.MkdirAll("Cyberpunk", 0700); err != nil {
			t.Fatal(err)
		}
		intent := Intent{ID: "00112233445566778899aabbccddeeff", RunID: "run-1", RootID: "test", Op: "move", From: "056 Rewards/helmet.zip", RelativePath: "Cyberpunk/helmet.zip", State: "moving", Bytes: 6}
		j.items[intent.ID] = intent
		return intent
	}
	t.Run("stopped after the new name was given", func(t *testing.T) {
		w, _, j := setup(t)
		intent := started(t, w, j)
		if err := w.Root.Link(intent.From, intent.RelativePath); err != nil {
			t.Skip("this file system has no hard links:", err)
		}
		if failures := w.Recover(context.Background(), "test"); len(failures) != 0 {
			t.Fatal(failures)
		}
		assertContents(t, w.Root, "Cyberpunk/helmet.zip", "helmet")
		missing(t, w, "056 Rewards/helmet.zip")
		if item := j.items[intent.ID]; item.State != "cleaned" || item.Outcome != "moved" {
			t.Fatalf("unexpected final intent: %+v", item)
		}
	})
	t.Run("stopped before anything was done", func(t *testing.T) {
		w, _, j := setup(t)
		intent := started(t, w, j)
		if failures := w.Recover(context.Background(), "test"); len(failures) != 0 {
			t.Fatal(failures)
		}
		assertContents(t, w.Root, "056 Rewards/helmet.zip", "helmet")
		missing(t, w, "Cyberpunk/helmet.zip")
		if item := j.items[intent.ID]; item.State != "cleaned" || item.Outcome != "interrupted" {
			t.Fatalf("unexpected final intent: %+v", item)
		}
	})
	t.Run("stopped after the old name was removed", func(t *testing.T) {
		w, _, j := setup(t)
		intent := started(t, w, j)
		if err := os.Rename(filepath.Join(w.Root.Name(), "056 Rewards", "helmet.zip"), filepath.Join(w.Root.Name(), "Cyberpunk", "helmet.zip")); err != nil {
			t.Fatal(err)
		}
		if failures := w.Recover(context.Background(), "test"); len(failures) != 0 {
			t.Fatal(failures)
		}
		assertContents(t, w.Root, "Cyberpunk/helmet.zip", "helmet")
		if item := j.items[intent.ID]; item.State != "cleaned" || item.Outcome != "moved" {
			t.Fatalf("unexpected final intent: %+v", item)
		}
	})
	t.Run("another file has the new name", func(t *testing.T) {
		w, _, j := setup(t)
		intent := started(t, w, j)
		held(t, w, "Cyberpunk/helmet.zip", "", "somebody's own")
		if failures := w.Recover(context.Background(), "test"); len(failures) != 0 {
			t.Fatal(failures)
		}
		assertContents(t, w.Root, "056 Rewards/helmet.zip", "helmet")
		assertContents(t, w.Root, "Cyberpunk/helmet.zip", "somebody's own")
		if item := j.items[intent.ID]; item.State != "cleaned" || item.Outcome != "interrupted" {
			t.Fatalf("unexpected final intent: %+v", item)
		}
	})
}

// An old name that cannot be removed leaves one file under two names, and no more.
func TestMoveWhoseOldNameStaysIsStillAMove(t *testing.T) {
	w, _, j := setup(t)
	w.remove = func(*os.Root, string) error { return errors.New("read-only folder") }
	spec := held(t, w, "056 Rewards/helmet.zip", "Cyberpunk/helmet.zip", "helmet")
	result, err := w.Move(context.Background(), spec)
	if err != nil || len(result.Warnings) == 0 {
		t.Fatalf("the move should succeed with a warning: %+v %v", result, err)
	}
	assertContents(t, w.Root, "056 Rewards/helmet.zip", "helmet")
	assertContents(t, w.Root, "Cyberpunk/helmet.zip", "helmet")
	if item := j.items[result.IntentID]; item.State != "cleaned" || item.Outcome != "moved" {
		t.Fatalf("unexpected final intent: %+v", item)
	}
	if pending, _ := j.Pending(context.Background()); len(pending) != 0 {
		t.Fatalf("nothing is left to recover, yet %+v", pending)
	}
}

// Only a file's owner may set its date. A file someone else copied in is moved all the
// same, and one that already has the source's date needs nothing set.
func TestMoveLeavesADateThatIsAlreadyRight(t *testing.T) {
	for name, apart := range map[string]time.Duration{"the same": 0, "a second apart": time.Second} {
		t.Run(name, func(t *testing.T) {
			w, _, _ := setup(t)
			w.times = func(*os.Root, string, time.Time, time.Time) error { return errors.New("operation not permitted") }
			spec := held(t, w, "056 Rewards/helmet.zip", "Cyberpunk/helmet.zip", "helmet")
			spec.ModifiedAt = spec.Modified.Add(apart)
			result, err := w.Move(context.Background(), spec)
			if err != nil || result.DateNotSet {
				t.Fatalf("the move should succeed with nothing to report: %+v %v", result, err)
			}
			assertContents(t, w.Root, "Cyberpunk/helmet.zip", "helmet")
			missing(t, w, "056 Rewards/helmet.zip")
		})
	}
}

func TestMoveSaysWhenTheDateCouldNotBeSet(t *testing.T) {
	w, _, j := setup(t)
	w.times = func(*os.Root, string, time.Time, time.Time) error { return errors.New("operation not permitted") }
	spec := held(t, w, "056 Rewards/helmet.zip", "Cyberpunk/helmet.zip", "helmet")
	spec.ModifiedAt = spec.Modified.Add(-time.Hour)
	result, err := w.Move(context.Background(), spec)
	if err != nil || !result.DateNotSet {
		t.Fatalf("the move should succeed and say its date was not set: %+v %v", result, err)
	}
	assertContents(t, w.Root, "Cyberpunk/helmet.zip", "helmet")
	missing(t, w, "056 Rewards/helmet.zip")
	if item := j.items[result.IntentID]; item.State != "cleaned" || item.Outcome != "moved" {
		t.Fatalf("unexpected final intent: %+v", item)
	}
}
