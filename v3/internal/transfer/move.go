package transfer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"github.com/TeeJS/filebridge-server/v3/internal/pathguard"
)

// SameDate is how far a file's date may be from the source's and still count as the
// same when a job compares dates.
const SameDate = 2 * time.Second

// MoveSpec names a file already at the destination and the path it goes to.
type MoveSpec struct {
	RunID, RootID, From, To string

	// Size and Modified are those of the file when it was compared with the source.
	// A file that differs from them now is left where it is.
	Size     int64
	Modified time.Time

	// ModifiedAt, when set, becomes the file's time, as for a download.
	ModifiedAt time.Time

	// RootBinding must equal the Writer's. It is copied into the intent.
	RootBinding RootBinding

	// BeforePublish, when set, is asked once, before anything is changed.
	BeforePublish func(context.Context) error `json:"-"`
}

// Move gives a file another path in the same root without copying it. The new name is
// a hard link to the file, which never replaces an existing file; only then is the old
// name removed. A stop in between leaves the file under both names, and Recover removes
// the old one. The file never has no name, and its content is never rewritten.
func (w *Writer) Move(ctx context.Context, spec MoveSpec) (out Result, err error) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	defer func() {
		if err != nil {
			err = safeFailure(err)
		}
	}()
	if w.Root == nil || w.Journal == nil || spec.RunID == "" || spec.RootID == "" {
		return out, errors.New("writer requires a root, durable journal and run identity")
	}
	if spec.RootBinding != w.RootBinding {
		return out, errors.New("destination binding does not match this root; preview again")
	}
	for _, name := range []string{spec.From, spec.To} {
		if err := pathguard.Relative(name); err != nil {
			return out, err
		}
	}
	first, second := spec.From, spec.To
	if strings.ToLower(second) < strings.ToLower(first) {
		first, second = second, first
	}
	if strings.EqualFold(first, second) {
		return out, errors.New("a file cannot be moved onto itself")
	}
	// Always taken in the same order, so two moves never wait for each other.
	for _, name := range []string{first, second} {
		release, err := w.paths.take(ctx, name)
		if err != nil {
			return out, err
		}
		defer release()
	}
	for _, name := range []string{spec.From, spec.To} {
		if err := noLinks(w.Root, name); err != nil {
			return out, err
		}
	}
	for _, suffix := range []string{".~fsync-old", ".~fsync-dl"} {
		if _, err := w.Root.Lstat(spec.To + suffix); err == nil {
			return out, errors.New("legacy recovery file exists; reconcile it before this run")
		} else if !errors.Is(err, os.ErrNotExist) {
			return out, err
		}
	}
	before, err := statOpen(w.Root, spec.From)
	if err != nil {
		return out, err
	}
	if before.Size() != spec.Size || !before.ModTime().Equal(spec.Modified) {
		return out, errors.New("the file changed since the preview and was left where it is")
	}
	if _, err := w.Root.Lstat(spec.To); err == nil {
		return out, fmt.Errorf("a file is already at the new path: %w", os.ErrExist)
	} else if !errors.Is(err, os.ErrNotExist) {
		return out, err
	}
	dirMode := w.DirMode
	if dirMode == 0 {
		dirMode = FolderMode
	}
	if err := MakeFolders(w.Root, path.Dir(spec.To), dirMode.Perm()); err != nil {
		return out, err
	}
	if spec.BeforePublish != nil {
		if err := spec.BeforePublish(ctx); err != nil {
			return out, fmt.Errorf("%w: %v", ErrPublishRefused, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return out, err
	}
	i := Intent{ID: hex.EncodeToString(token[:]), RunID: spec.RunID, RootID: spec.RootID, RootBinding: spec.RootBinding, Op: "move", From: spec.From, RelativePath: spec.To, State: "moving", Bytes: spec.Size}
	out.IntentID = i.ID
	if err := w.save(ctx, &i); err != nil {
		return out, fmt.Errorf("record move intent: %w", err)
	}
	link := w.link
	if link == nil {
		link = (*os.Root).Link
	}
	closing := context.WithoutCancel(ctx)
	if err := link(w.Root, spec.From, spec.To); err != nil {
		// Nothing was changed. The old name is the only one, as before.
		i.Fault = scrub(err.Error())
		i.State, i.Outcome = "cleaned", "interrupted"
		_ = w.save(closing, &i)
		return out, fmt.Errorf("the file could not be given its new path without copying it: %w", err)
	}
	// A file that already has the source's date is left as it is. Only a file's owner may
	// set its date, and a held file may have been put there by somebody else.
	if !spec.ModifiedAt.IsZero() && !before.ModTime().Equal(spec.ModifiedAt) {
		times := w.times
		if times == nil {
			times = setTimes
		}
		if err := times(w.Root, spec.To, time.Now(), spec.ModifiedAt); err != nil {
			apart := spec.ModifiedAt.Sub(before.ModTime())
			out.DateNotSet = apart > SameDate || apart < -SameDate
		}
	}
	if err := syncParent(w.Root, spec.To); err != nil && !w.warnedDirectorySync.Swap(true) {
		out.Warnings = append(out.Warnings, "filesystem does not support directory flush; power-loss durability is limited")
	}
	if err := w.unname(spec.From); err != nil {
		// The file has its new path and stays under its old name as well. That is a
		// second name for one file, not a failure: nothing is lost and nothing is owed.
		i.Fault = scrub(err.Error())
		out.Warnings = append(out.Warnings, "a file was moved, but its old name could not be removed: "+spec.From)
	}
	_ = syncParent(w.Root, spec.From)
	i.State, i.Outcome = "cleaned", "moved"
	if err := w.save(closing, &i); err != nil {
		return out, fmt.Errorf("file moved; journal recovery required: %w", err)
	}
	out.Bytes = spec.Size
	return out, nil
}

// unname removes the old name of a moved file. A name that is already gone is no error.
func (w *Writer) unname(name string) error {
	remove := w.remove
	if remove == nil {
		remove = (*os.Root).Remove
	}
	if err := remove(w.Root, name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// statOpen describes a regular file through an open handle, so two results can be
// compared with os.SameFile on every platform.
func statOpen(root *os.Root, name string) (os.FileInfo, error) {
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	return info, nil
}

// recoverMove settles a move that did not finish. It only ever removes the old name,
// and only when the new name is the same file. It never leaves a move for review.
func (w *Writer) recoverMove(ctx context.Context, i *Intent) error {
	if pathguard.Relative(i.From) != nil {
		return errors.New("invalid recovery record")
	}
	next, err := statOpen(w.Root, i.RelativePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	moved := err == nil
	if moved {
		old, err := statOpen(w.Root, i.From)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return err
		case os.SameFile(old, next):
			// An old name that cannot be removed stays; the move itself is done.
			if err := w.unname(i.From); err != nil {
				i.Fault = scrub(err.Error())
			}
		default:
			moved = false // another file has the new name; both are left as they are
		}
	}
	i.State, i.Outcome = "cleaned", "interrupted"
	if moved {
		i.Outcome = "moved"
	}
	return w.save(ctx, i)
}
