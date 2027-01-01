package drive

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/TeeJS/filebridge-server/v3/internal/model"
)

// A job that keeps each file once does not store a file it already holds a second time.
//
// A holding folder is a folder at the top of the source whose name matches one of the
// job's patterns, such as "057 Rewards" for "### *". The source lists a file there until
// it files it in its lasting folder, and often lists it in both.
//
//   - A new file in a holding folder that the job already holds anywhere is left out.
//   - A new file outside one is moved there from the place it is held, when that place
//     is a holding folder or a path the source no longer lists.
//   - A file held at a path the source still lists outside a holding folder stays, and
//     the new one is downloaded beside it.
//
// Two files are the same only when the source's MD5 equals the MD5 of the held file,
// read from the destination. A name or a size alone never counts.

// Move is a held file that goes to the path the source now lists it at.
type Move struct {
	From string `json:"from"`
	To   string `json:"to"`
	// File is what the source lists at To. It is downloaded if the move cannot be made.
	File File `json:"file"`
	// Size and Modified are those of the held file when it was compared. A file that
	// has changed since is left where it is.
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
}

// Sum is the checksum of a destination file. It holds while the size and time do.
type Sum struct {
	Size     int64  `json:"size"`
	Modified int64  `json:"modified"`
	MD5      string `json:"md5"`
}

// Memory carries the checksums of destination files from one plan to the next, so a
// held file is read once and not at every preview. Sums is keyed by the path inside
// the storage location. PlanDrive replaces it and sets Changed when it differs.
type Memory struct {
	Sums    map[string]Sum
	Changed bool
}

type memoryKey struct{}

// WithMemory gives PlanDrive the checksums it worked out before.
func WithMemory(ctx context.Context, memory *Memory) context.Context {
	return context.WithValue(ctx, memoryKey{}, memory)
}

type stageKey struct{}

// Stage receives what the planner does after the scan of the source: the number of
// destination files looked at or read so far, and the one it is on.
type Stage func(phase string, done int, current string)

// WithStage makes PlanDrive report its work on the files already at the destination.
func WithStage(ctx context.Context, report Stage) context.Context {
	return context.WithValue(ctx, stageKey{}, report)
}

const (
	StageLooking   = "looking"   // listing the files already at the destination
	StageComparing = "comparing" // reading one of them to compare it
)

// once collects, during the scan, what a job that keeps each file once needs afterwards.
type once struct {
	holding []*regexp.Regexp
	wanted  []wanted
	// Keys are Fold of a path inside the storage location.
	files   map[string]bool // files the source lists
	folders map[string]bool // folders the source lists
	opened  map[string]bool // folders whose content was read
}

// wanted is a new file with a checksum: the copy and the action the scan planned for it.
type wanted struct{ copy, action int }

type held struct {
	path        string
	size        int64
	modified    time.Time
	holding     bool
	sum         string
	read, taken bool
}

func newOnce(job model.JobDraft, destination string) *once {
	if !job.KeepOnce {
		return nil
	}
	return &once{holding: compileGlobs(job.HoldingFolders), files: map[string]bool{}, folders: map[string]bool{Fold(destination): true}, opened: map[string]bool{}}
}

func (o *once) sawFile(target string) {
	if o != nil {
		o.files[Fold(target)] = true
	}
}
func (o *once) sawFolder(target string) {
	if o != nil {
		o.folders[Fold(target)] = true
	}
}
func (o *once) openedFolder(target string) {
	if o != nil {
		o.opened[Fold(target)] = true
	}
}

// inHolding reports whether a path below the destination is inside a holding folder.
func (o *once) inHolding(destination, target string) bool {
	top, _, inside := strings.Cut(strings.TrimPrefix(target, destination+"/"), "/")
	if !inside {
		return false
	}
	for _, pattern := range o.holding {
		if pattern.MatchString(top) {
			return true
		}
	}
	return false
}

// mayBeListed reports whether the source may still list a held file at its own path:
// it lists the file, or it lists a folder above it whose content could not be read.
func (o *once) mayBeListed(destination, target string) bool {
	if o.files[Fold(target)] {
		return true
	}
	for folder := path.Dir(target); ; folder = path.Dir(folder) {
		key := Fold(folder)
		if o.folders[key] && !o.opened[key] {
			return true
		}
		if folder == destination || folder == "." || folder == "/" {
			return false
		}
	}
}

// settle decides, after the scan, which of the new files are moved or left out.
func (o *once) settle(ctx context.Context, root *os.Root, p *Plan) error {
	if o == nil || len(o.wanted) == 0 {
		return nil
	}
	stage, _ := ctx.Value(stageKey{}).(Stage)
	if stage == nil {
		stage = func(string, int, string) {}
	}
	memory, _ := ctx.Value(memoryKey{}).(*Memory)
	if memory == nil {
		memory = &Memory{}
	}
	sizes, replaced := map[int64]bool{}, map[string]bool{}
	for _, item := range o.wanted {
		size, _ := p.Copies[item.copy].File.ByteSize()
		sizes[*size] = true
	}
	for _, copy := range p.Copies {
		if copy.Destination.Exists {
			// About to be replaced, so its content is not kept.
			replaced[Fold(copy.RelativePath)] = true
		}
	}
	sums := map[string]Sum{}
	listed := false
	// What was read is kept even when the plan is cancelled while it compares.
	defer func() {
		if listed {
			memory.Changed = !maps.Equal(memory.Sums, sums)
			memory.Sums = sums
		}
	}()
	bySize := map[int64][]*held{}
	looked := 0
	err := fs.WalkDir(root.FS(), p.Destination, func(name string, entry fs.DirEntry, err error) error {
		if stop := ctx.Err(); stop != nil {
			return stop
		}
		if err != nil || !entry.Type().IsRegular() {
			return nil // a folder that cannot be read holds nothing to compare
		}
		if strings.HasPrefix(entry.Name(), ".filebridge3-") || strings.HasSuffix(entry.Name(), ".~fsync-old") || strings.HasSuffix(entry.Name(), ".~fsync-dl") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		if looked++; looked%200 == 1 {
			stage(StageLooking, looked, path.Dir(name))
		}
		if sum, known := memory.Sums[name]; known && sum.Size == info.Size() && sum.Modified == info.ModTime().UnixNano() {
			sums[name] = sum
		}
		if sizes[info.Size()] && !replaced[Fold(name)] {
			bySize[info.Size()] = append(bySize[info.Size()], &held{path: name, size: info.Size(), modified: info.ModTime(), holding: o.inHolding(p.Destination, name)})
		}
		return nil
	})
	if err != nil {
		return err
	}
	listed = true
	for _, group := range bySize {
		sort.Slice(group, func(i, j int) bool {
			if group[i].holding != group[j].holding {
				return group[i].holding
			}
			return group[i].path < group[j].path
		})
	}
	compared := 0
	sumOf := func(file *held) string {
		if file.read {
			return file.sum
		}
		file.read = true
		if sum, known := sums[file.path]; known {
			file.sum = sum.MD5
			return file.sum
		}
		compared++
		stage(StageComparing, compared, file.path)
		source, err := root.Open(file.path)
		if err != nil {
			return ""
		}
		defer source.Close()
		info, err := source.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() != file.size || !info.ModTime().Equal(file.modified) {
			return ""
		}
		hash := md5.New()
		if _, err = io.Copy(hash, &contextReader{ctx: ctx, source: source}); err != nil {
			return ""
		}
		file.sum = hex.EncodeToString(hash.Sum(nil))
		sums[file.path] = Sum{Size: file.size, Modified: file.modified.UnixNano(), MD5: file.sum}
		return file.sum
	}
	find := func(file File, size int64, usable func(*held) bool) *held {
		for _, candidate := range bySize[size] {
			if ctx.Err() == nil && usable(candidate) && strings.EqualFold(sumOf(candidate), file.MD5) {
				return candidate
			}
		}
		return nil
	}
	// Files outside a holding folder are settled first: each is where its content is
	// kept. Only then is a file in a holding folder known to be a second copy.
	order := make([]wanted, 0, len(o.wanted))
	for _, inHolding := range []bool{false, true} {
		for _, item := range o.wanted {
			if o.inHolding(p.Destination, p.Copies[item.copy].RelativePath) == inHolding {
				order = append(order, item)
			}
		}
	}
	coming := map[string]bool{} // content that a download or a move of this plan brings
	moves := map[int]Move{}
	dropped := map[int]bool{}
	for _, item := range order {
		if err := ctx.Err(); err != nil {
			return err
		}
		copy := p.Copies[item.copy]
		sizePointer, _ := copy.File.ByteSize()
		size := *sizePointer
		content := strings.ToLower(copy.File.MD5) + ":" + copy.File.Size
		if !o.inHolding(p.Destination, copy.RelativePath) {
			source := find(copy.File, size, func(file *held) bool {
				return !file.taken && (file.holding || !o.mayBeListed(p.Destination, file.path))
			})
			if source != nil {
				source.taken = true
				moves[item.copy] = Move{From: source.path, To: copy.RelativePath, File: copy.File, Size: source.size, Modified: source.modified}
				p.Actions[item.action] = model.PreviewAction{RelativePath: copy.RelativePath, Action: "move", Reason: "already here", Bytes: &size, From: source.path}
			}
			coming[content] = true
			continue
		}
		if coming[content] || find(copy.File, size, func(*held) bool { return true }) != nil {
			dropped[item.copy] = true
			p.Actions[item.action].Action = ""
			p.Duplicates++
			continue
		}
		coming[content] = true
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	copies := make([]Copy, 0, len(p.Copies))
	for index, copy := range p.Copies {
		if move, moved := moves[index]; moved {
			p.Moves = append(p.Moves, move)
		} else if !dropped[index] {
			copies = append(copies, copy)
		}
	}
	actions := make([]model.PreviewAction, 0, len(p.Actions))
	for _, action := range p.Actions {
		if action.Action != "" {
			actions = append(actions, action)
		}
	}
	p.Copies, p.Actions = copies, actions
	return nil
}
