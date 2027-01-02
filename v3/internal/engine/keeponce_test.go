package engine

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TeeJS/filebridge-server/v3/internal/auth"
	"github.com/TeeJS/filebridge-server/v3/internal/drive"
	"github.com/TeeJS/filebridge-server/v3/internal/model"
	"github.com/TeeJS/filebridge-server/v3/internal/store"
	"github.com/TeeJS/filebridge-server/v3/internal/transfer"
)

// folderTree is a source with folders. A file's content is its ID's entry.
type folderTree struct {
	children map[string][]drive.File
	content  map[string]string
	opened   []string
}

func (s *folderTree) Metadata(context.Context, string, string) (drive.File, error) {
	return drive.File{ID: "root", Name: "Armory", MIME: drive.FolderMIME}, nil
}
func (s *folderTree) Children(_ context.Context, id, _ string) ([]drive.File, error) {
	return s.children[id], nil
}
func (s *folderTree) Open(_ context.Context, file drive.File) (io.ReadCloser, error) {
	s.opened = append(s.opened, file.Name)
	return io.NopCloser(strings.NewReader(s.content[file.ID])), nil
}
func (s *folderTree) file(id, name, content string) drive.File {
	sum := md5.Sum([]byte(content))
	s.content[id] = content
	return drive.File{ID: id, Name: name, MIME: "application/zip", Size: strconv.Itoa(len(content)), MD5: hex.EncodeToString(sum[:]), Modified: "2026-12-01T12:00:00Z"}
}

// keepOnceJob is a job that keeps each file once. The destination already holds
// helmet.zip and extra.zip in last month's folder. The source now lists the helmet in
// its category folder, and extra.zip again, with one new file, in this month's folder.
func keepOnceJob(t *testing.T) (*Engine, auth.Principal, model.Job, *folderTree, string) {
	t.Helper()
	e, owner, job, _ := setupRun(t, true)
	source := &folderTree{children: map[string][]drive.File{}, content: map[string]string{}}
	source.children["root"] = []drive.File{{ID: "c", Name: "Cyberpunk", MIME: drive.FolderMIME}, {ID: "m", Name: "057 Rewards", MIME: drive.FolderMIME}}
	source.children["c"] = []drive.File{source.file("h", "helmet.zip", "helmet")}
	source.children["m"] = []drive.File{source.file("x", "extra.zip", "extra"), source.file("n", "new.zip", "new!")}
	e.Options.DriveSource = source
	draft := job.JobDraft
	draft.KeepOnce, draft.Compare = true, model.Compare{Mode: "changed", Time: true, Size: true}
	job, err := e.SaveJob(context.Background(), owner, job.ID, job.Revision, draft)
	if err != nil || !job.KeepOnce || len(job.HoldingFolders) != 1 || job.HoldingFolders[0] != model.DefaultHoldingFolder {
		t.Fatal(job.KeepOnce, job.HoldingFolders, err)
	}
	models := filepath.Join(e.Options.Roots[0].Path, "models")
	for name, content := range map[string]string{"056 Rewards/helmet.zip": "helmet", "056 Rewards/extra.zip": "extra"} {
		file := filepath.Join(models, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return e, owner, job, source, models
}

func runNow(t *testing.T, e *Engine, owner auth.Principal, job model.Job, request string, before func()) model.RunDetail {
	t.Helper()
	ctx := context.Background()
	queued, err := e.RunJob(ctx, owner, job.ID, RunRequest{ExpectedRevision: job.Revision, RequestID: request})
	if err != nil {
		t.Fatal(err)
	}
	if before != nil {
		before()
	}
	e.execute(ctx, queued.ID)
	detail, err := e.GetRun(ctx, owner, queued.ID, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	return detail
}

func read(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	if errors.Is(err, os.ErrNotExist) {
		return "(none)"
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestAJobThatKeepsEachFileOnceMovesAHeldFileAndLeavesOutASecondCopy(t *testing.T) {
	e, owner, job, source, models := keepOnceJob(t)
	ctx := context.Background()
	proposal, err := e.Preview(ctx, owner, job.ID, model.PreviewRequest{ExpectedRevision: job.Revision, RequestID: "keep-once-preview"})
	if err != nil {
		t.Fatal(err)
	}
	counts := proposal.Preview.Counts
	if *counts.Files != 1 || counts.Moves != 1 || counts.Duplicates != 1 {
		t.Fatalf("%+v", counts)
	}
	// The preview lists the download and the move, not the file that is left out.
	listed := []string{}
	for _, action := range proposal.Preview.Actions.Items {
		listed = append(listed, action.Action+" "+action.RelativePath+" from "+action.From)
	}
	if got := strings.Join(listed, "; "); got != "download models/057 Rewards/new.zip from ; move models/Cyberpunk/helmet.zip from models/056 Rewards/helmet.zip" {
		t.Fatal(got)
	}
	if read(t, filepath.Join(models, "056 Rewards", "helmet.zip")) != "helmet" {
		t.Fatal("a preview moved a file")
	}

	got := runNow(t, e, owner, job, "keep-once-first", nil)
	if got.State != "succeeded" || got.Files != 1 || got.Moved != 1 || got.Bytes != 4 || strings.Contains(strings.Join(got.Warnings, " "), "moved") {
		t.Fatalf("%+v", got)
	}
	outcomes := []string{}
	for _, outcome := range got.Outcomes.Items {
		outcomes = append(outcomes, outcome.State+" "+outcome.RelativePath+" "+outcome.From)
	}
	sort.Strings(outcomes)
	if got := strings.Join(outcomes, "; "); got != "downloaded models/057 Rewards/new.zip ; moved models/Cyberpunk/helmet.zip models/056 Rewards/helmet.zip" {
		t.Fatal(got)
	}
	for name, want := range map[string]string{
		"Cyberpunk/helmet.zip":   "helmet",
		"056 Rewards/helmet.zip": "(none)", // moved, not copied
		"056 Rewards/extra.zip":  "extra",
		"057 Rewards/extra.zip":  "(none)", // already held, so left out
		"057 Rewards/new.zip":    "new!",
	} {
		if got := read(t, filepath.Join(models, filepath.FromSlash(name))); got != want {
			t.Fatalf("%s: %q, want %q", name, got, want)
		}
	}
	if strings.Join(source.opened, " ") != "new.zip" {
		t.Fatalf("downloaded %v", source.opened)
	}
	// The moved file has the source's time, so the next run sees it as unchanged.
	info, _ := os.Stat(filepath.Join(models, "Cyberpunk", "helmet.zip"))
	if !info.ModTime().Equal(time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)) {
		t.Fatal(info.ModTime())
	}

	again := runNow(t, e, owner, job, "keep-once-again", nil)
	if again.State != "succeeded" || again.Files != 0 || again.Moved != 0 || len(source.opened) != 1 {
		t.Fatalf("the second run was not quiet: %+v %v", again, source.opened)
	}
	// What was read to compare is remembered, so the next preview does not read it again.
	row, err := e.State.Get(ctx, sumsKind, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	sums, err := store.Decode[map[string]drive.Sum](row)
	if err != nil || sums["models/056 Rewards/extra.zip"].MD5 == "" {
		t.Fatal(sums, err)
	}
}

func TestAHeldFileThatChangedIsDownloadedInsteadOfMoved(t *testing.T) {
	e, owner, job, source, models := keepOnceJob(t)
	old := filepath.Join(models, "056 Rewards", "helmet.zip")
	got := runNow(t, e, owner, job, "keep-once-changed", func() {
		// Changed after the preview compared it.
		if err := os.WriteFile(old, []byte("my own edit"), 0600); err != nil {
			t.Fatal(err)
		}
	})
	if got.State != "succeeded" || got.Files != 2 || got.Moved != 0 || !strings.Contains(strings.Join(got.Warnings, " "), "models/Cyberpunk/helmet.zip could not be moved") {
		t.Fatalf("%+v", got)
	}
	if read(t, old) != "my own edit" || read(t, filepath.Join(models, "Cyberpunk", "helmet.zip")) != "helmet" {
		t.Fatal("the changed file was not kept, or the listed one not downloaded")
	}
	if strings.Join(source.opened, " ") != "helmet.zip new.zip" {
		t.Fatalf("downloaded %v", source.opened)
	}
}

func TestOnlyAGoogleDriveJobKeepsEachFileOnce(t *testing.T) {
	draft := draftJob()
	draft.KeepOnce, draft.HoldingFolders = true, []string{" Monthly ", "", "Monthly"}
	draft.Defaults("UTC")
	if !draft.KeepOnce || len(draft.HoldingFolders) != 1 || draft.HoldingFolders[0] != "Monthly" {
		t.Fatalf("%v %q", draft.KeepOnce, draft.HoldingFolders)
	}
	draft.Provider, draft.SourceURL = "web", "https://site.example.test/"
	draft.Defaults("UTC")
	if draft.KeepOnce || draft.HoldingFolders != nil {
		t.Fatal("a web job kept a Google Drive setting")
	}
}

// A move finished just before the engine stopped is counted once when it starts again.
func TestStartupCountsAMoveThatWasMadeBeforeTheEngineStopped(t *testing.T) {
	e, owner, job, _, models := keepOnceJob(t)
	ctx := context.Background()
	run, err := e.RunJob(ctx, owner, job.ID, RunRequest{ExpectedRevision: job.Revision, RequestID: "keep-once-restart"})
	if err != nil {
		t.Fatal(err)
	}
	if err = e.State.Update(ctx, func(tx *store.Tx) error {
		r, err := tx.Get(ctx, "run", run.ID)
		if err != nil {
			return err
		}
		value, err := store.Decode[runRecord](r)
		if err != nil {
			return err
		}
		value.View.State = "running"
		next, _ := store.Encode("run", run.ID, value)
		next.JobID = r.JobID
		next.State = "running"
		_, err = tx.Put(ctx, next, r.Version)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, writer, _ := e.Root("pilot")
	info, err := os.Stat(filepath.Join(models, "056 Rewards", "helmet.zip"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = writer.Move(ctx, transfer.MoveSpec{RunID: run.ID, RootID: "pilot", From: "models/056 Rewards/helmet.zip", To: "models/Cyberpunk/helmet.zip", Size: info.Size(), Modified: info.ModTime(), RootBinding: writer.RootBinding}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = e.Start(ctx); err != nil {
			t.Fatal(err)
		}
		finished := waitRun(t, e, owner, run.ID)
		if finished.State != "interrupted" || finished.Moved != 1 || finished.Files != 0 || finished.Outcomes.Total != 1 || finished.Outcomes.Items[0].From != "models/056 Rewards/helmet.zip" {
			t.Fatalf("the move was not reconciled once: %+v", finished)
		}
		e.Stop()
	}
}

func TestAMoveWhoseDateCouldNotBeSetIsMarkedAndCountedOnce(t *testing.T) {
	if got := movedOutcome("056 Rewards/helmet.zip", "Cyberpunk/helmet.zip", 6, false); got.State != "moved" || got.Message != "" || got.From != "056 Rewards/helmet.zip" {
		t.Fatalf("a plain move carries no note: %+v", got)
	}
	if got := movedOutcome("056 Rewards/helmet.zip", "Cyberpunk/helmet.zip", 6, true); got.State != "moved" || !strings.Contains(got.Message, "date") {
		t.Fatalf("the file should say its date was not set: %+v", got)
	}
	if one, many := undatedWarning(1), undatedWarning(68); !strings.HasPrefix(one, "1 moved file ") || !strings.HasPrefix(many, "68 moved files ") {
		t.Fatalf("unexpected warnings: %q %q", one, many)
	}
}
