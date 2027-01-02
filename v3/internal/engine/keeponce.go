package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/TeeJS/filebridge-server/v3/internal/drive"
	"github.com/TeeJS/filebridge-server/v3/internal/events"
	"github.com/TeeJS/filebridge-server/v3/internal/model"
	"github.com/TeeJS/filebridge-server/v3/internal/store"
	"github.com/TeeJS/filebridge-server/v3/internal/transfer"
)

// sumsKind holds, under a job's ID, the checksums of destination files that the job
// read to compare them with the source. It only saves reading them again: a missing
// or outdated record costs time, never a wrong answer, because every entry is used
// only while the file still has the size and time it was read with.
const sumsKind = "sums"

// keepOnceMemory gives the plan of a job that keeps each file once the checksums it
// worked out before, and shows its work on the files already at the destination.
// The returned function stores what the plan added, also after a cancelled plan.
func (e *Engine) keepOnceMemory(ctx context.Context, jobID string, draft model.JobDraft) (context.Context, func()) {
	if !draft.KeepOnce {
		return ctx, func() {}
	}
	memory := &drive.Memory{Sums: map[string]drive.Sum{}}
	var version int64
	if row, err := e.State.Get(ctx, sumsKind, jobID); err == nil {
		version = row.Version
		if sums, err := store.Decode[map[string]drive.Sum](row); err == nil && sums != nil {
			memory.Sums = sums
		}
	}
	planning := drive.WithMemory(ctx, memory)
	planning = drive.WithStage(planning, func(phase string, done int, current string) {
		e.previewStep(jobID, func(view *model.PreviewActivity) {
			view.Phase = fmt.Sprintf("Looked at %d %s already here", done, plural(done, "file"))
			if phase == drive.StageComparing {
				view.Phase = fmt.Sprintf("Comparing with files already here, file %d", done)
			}
			view.Detail, view.Done = current, done
		})
	})
	return planning, func() {
		if !memory.Changed {
			return
		}
		record, err := store.Encode(sumsKind, jobID, memory.Sums)
		if err != nil {
			return
		}
		record.JobID, record.State = jobID, "stored"
		saving := context.WithoutCancel(ctx)
		_ = e.State.Update(saving, func(tx *store.Tx) error {
			_, err := tx.Put(saving, record, version)
			return err
		})
	}
}

func movedOutcome(from, to string, bytes int64, dateNotSet bool) model.FileOutcome {
	outcome := model.FileOutcome{RelativePath: to, State: "moved", Bytes: bytes, From: from}
	if dateNotSet {
		outcome.Message = "Its date could not be set to the source's."
	}
	return outcome
}

// undatedWarning is the one line a run shows for every moved file that kept its own date.
func undatedWarning(files int) string {
	what := "files"
	if files == 1 {
		what = "file"
	}
	return fmt.Sprintf("%d moved %s could not be given the source's date. This happens when another user owns the file. They are marked in the list of files. A job that compares dates downloads them again on its next run.", files, what)
}

// moveHeld gives the files a job already holds the paths the source now lists them at.
// It returns the files to download: those of the plan, and before them every file whose
// move could not be made. It returns none when the run must stop, and cancels the run
// when the owner asked for that. An error means a result could not be recorded.
func (e *Engine) moveHeld(ctx context.Context, cancel context.CancelFunc, run runRecord, moves []drive.Move, copies []drive.Copy, writer *transfer.Writer, announce func(string) error, failures *int) ([]drive.Copy, error) {
	id := run.View.ID
	recording := context.WithoutCancel(ctx)
	instead := []drive.Copy{}
	undated := 0
	defer func() {
		if undated > 0 {
			e.addWarnings(recording, id, []string{undatedWarning(undated)})
		}
	}()
	for _, move := range moves {
		if ctx.Err() != nil {
			return nil, nil
		}
		if err := announce(move.To); err != nil {
			if errors.Is(err, context.Canceled) {
				cancel()
				return nil, nil
			}
			*failures++
			e.recordOutcome(recording, id, model.FileOutcome{RelativePath: move.To, State: "failed", Message: safeMessage(err)})
			return nil, nil
		}
		if _, _, _, err := e.rootWithBinding(run.DestinationRootID, &run.RootBinding); err != nil {
			*failures++
			e.recordOutcome(recording, id, model.FileOutcome{RelativePath: move.To, State: "failed", Message: safeMessage(err)})
			return nil, nil
		}
		e.Events.Publish(events.Change{Kind: "run", ID: id, JobID: run.View.JobID})
		result, err := writer.Move(ctx, transfer.MoveSpec{RunID: id, RootID: run.DestinationRootID, From: move.From, To: move.To, Size: move.Size, Modified: move.Modified, ModifiedAt: move.File.ModifiedAt(), RootBinding: run.RootBinding, BeforePublish: func(check context.Context) error { return e.checkPublication(check, run) }})
		if err == nil {
			if err = e.recordOutcome(recording, id, movedOutcome(move.From, move.To, result.Bytes, result.DateNotSet)); err != nil {
				return nil, err
			}
			if result.DateNotSet {
				undated++
			}
			if len(result.Warnings) > 0 {
				e.addWarnings(recording, id, result.Warnings)
			}
			continue
		}
		if ctx.Err() != nil {
			return nil, nil
		}
		if errors.Is(err, transfer.ErrPublishRefused) {
			// The run is no longer allowed to change this destination; a download
			// would be refused for the same reason.
			*failures++
			if err = e.recordOutcome(recording, id, model.FileOutcome{RelativePath: move.To, State: "failed", Message: safeMessage(err)}); err != nil {
				return nil, err
			}
			continue
		}
		instead = append(instead, drive.Copy{RelativePath: move.To, File: move.File, Reason: "new file"})
		size, _ := move.File.ByteSize()
		if err = e.downloadInstead(recording, id, fmt.Sprintf("%s could not be moved from %s, so it is downloaded: %s", move.To, move.From, safeMessage(err)), size); err != nil {
			return nil, err
		}
	}
	return append(instead, copies...), nil
}

// downloadInstead notes why a held file is downloaded after all, and adds it to what
// the run has to download.
func (e *Engine) downloadInstead(ctx context.Context, id, warning string, size *int64) error {
	return e.State.Update(ctx, func(tx *store.Tx) error {
		r, err := tx.Get(ctx, "run", id)
		if err != nil {
			return err
		}
		run, err := store.Decode[runRecord](r)
		if err != nil {
			return err
		}
		run.View.Warnings = append(run.View.Warnings, warning)
		if size != nil && run.BytesTotal != nil {
			total := *run.BytesTotal + *size
			run.BytesTotal = &total
			if run.View.Progress != nil {
				run.View.Progress.BytesTotal = &total
			}
		}
		next, err := store.Encode("run", id, run)
		if err != nil {
			return err
		}
		next.JobID = r.JobID
		next.State = r.State
		_, err = tx.Put(ctx, next, r.Version)
		return err
	})
}
