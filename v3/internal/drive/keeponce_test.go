package drive

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TeeJS/filebridge-server/v3/internal/model"
)

// have writes a destination file and returns the source file with that content.
func have(t *testing.T, directory, relative, content string) {
	t.Helper()
	name := filepath.Join(directory, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func listed(id, name, content string) File {
	sum := md5.Sum([]byte(content))
	return File{ID: id, Name: name, MIME: "application/zip", Size: strconv.Itoa(len(content)), MD5: hex.EncodeToString(sum[:])}
}

func folder(id, name string) File { return File{ID: id, Name: name, MIME: FolderMIME} }

// planOnce plans a job that keeps each file once and describes the result in one line:
// downloads, then moves as "from>to", then the number of files left out.
func planOnce(t *testing.T, directory string, source tree, change func(*model.JobDraft)) (string, Plan) {
	t.Helper()
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	job := model.JobDraft{RelativeDestination: "models", Compare: model.Compare{Mode: "changed", Size: true}, KeepOnce: true, HoldingFolders: []string{model.DefaultHoldingFolder}}
	if change != nil {
		change(&job)
	}
	plan, err := PlanDrive(context.Background(), source, root, job, "root", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, copy := range plan.Copies {
		got = append(got, "get "+strings.TrimPrefix(copy.RelativePath, "models/"))
	}
	for _, move := range plan.Moves {
		got = append(got, "move "+strings.TrimPrefix(move.From, "models/")+">"+strings.TrimPrefix(move.To, "models/"))
	}
	got = append(got, "left out "+strconv.Itoa(plan.Duplicates))
	return strings.Join(got, "; "), plan
}

func TestAFileListedAgainInANumberedFolderIsLeftOut(t *testing.T) {
	directory := t.TempDir()
	have(t, directory, "models/056 Rewards/Instant Exclusives/helmet.zip", "helmet")
	got, plan := planOnce(t, directory, tree{
		"root": {folder("m", "057 Rewards")},
		"m":    {folder("x", "Instant Exclusives"), listed("new", "january.zip", "january")},
		"x":    {listed("h", "helmet.zip", "helmet")},
	}, nil)
	if got != "get 057 Rewards/january.zip; left out 1" {
		t.Fatal(got)
	}
	// A preview lists what will be downloaded, not what is left out.
	if len(plan.Actions) != 1 || plan.Actions[0].Action != "download" || plan.Counts().Duplicates != 1 {
		t.Fatal(plan.Actions, plan.Counts())
	}
}

func TestAFileNowListedInACategoryFolderIsMovedThere(t *testing.T) {
	directory := t.TempDir()
	have(t, directory, "models/056 Rewards/056 - December/Revolver/revolver.zip", "revolver")
	got, plan := planOnce(t, directory, tree{
		"root": {folder("c", "Cyberpunk"), folder("m", "057 Rewards")},
		"c":    {folder("cr", "Revolver")},
		"cr":   {listed("r2", "revolver.zip", "revolver")},
		"m":    {folder("d", "056 - December")},
		"d":    {folder("dr", "Revolver")},
		"dr":   {listed("r1", "revolver.zip", "revolver")},
	}, nil)
	// The category folder gets the copy; the numbered folder does not get another.
	if got != "move 056 Rewards/056 - December/Revolver/revolver.zip>Cyberpunk/Revolver/revolver.zip; left out 1" {
		t.Fatal(got)
	}
	action := plan.Actions[0]
	if len(plan.Actions) != 1 || action.Action != "move" || action.From != "models/056 Rewards/056 - December/Revolver/revolver.zip" || plan.Counts().Moves != 1 || *plan.Counts().Files != 0 {
		t.Fatal(plan.Actions, plan.Counts())
	}
}

func TestAFileFollowsTheSourceToItsNewFolder(t *testing.T) {
	directory := t.TempDir()
	// The source no longer lists the old folder, and does still list the kept one.
	have(t, directory, "models/Helmets Armor/Boba/boba.zip", "boba")
	have(t, directory, "models/Halo/chief.zip", "chief")
	got, _ := planOnce(t, directory, tree{
		"root": {folder("s", "Star Wars"), folder("h", "Halo"), folder("u", "Mashups")},
		"s":    {listed("b", "boba.zip", "boba")},
		"h":    {listed("c1", "chief.zip", "chief")},
		"u":    {listed("c2", "chief.zip", "chief")},
	}, nil)
	// Two category folders that the source both lists each keep their file.
	if got != "get Mashups/chief.zip; move Helmets Armor/Boba/boba.zip>Star Wars/boba.zip; left out 0" {
		t.Fatal(got)
	}
}

func TestOnlyTheSameContentCounts(t *testing.T) {
	directory := t.TempDir()
	have(t, directory, "models/056 Rewards/helmet.zip", "helmet v1")
	have(t, directory, "models/056 Rewards/notes.txt", "my notes")
	got, _ := planOnce(t, directory, tree{
		"root": {folder("c", "Category")},
		// Same size as the kept files, other content: a new version, and somebody's own file.
		"c": {listed("a", "helmet.zip", "helmet v2"), listed("b", "readme.txt", "no notes")},
	}, nil)
	if got != "get Category/helmet.zip; get Category/readme.txt; left out 0" {
		t.Fatal(got)
	}
}

func TestANewFileListedTwiceIsDownloadedOnce(t *testing.T) {
	got, _ := planOnce(t, t.TempDir(), tree{
		"root": {folder("m", "057 Rewards"), folder("c", "Category")},
		"m":    {listed("a", "new.zip", "new"), listed("o", "only here.zip", "only")},
		"c":    {listed("b", "new.zip", "new")},
	}, nil)
	// The category folder is where it is kept, whichever the source lists first.
	if got != "get 057 Rewards/only here.zip; get Category/new.zip; left out 1" {
		t.Fatal(got)
	}
}

func TestOneKeptFileIsMovedOnlyOnce(t *testing.T) {
	directory := t.TempDir()
	have(t, directory, "models/056 Rewards/a.zip", "same")
	got, _ := planOnce(t, directory, tree{
		"root": {folder("c", "Category"), folder("d", "Other")},
		"c":    {listed("a", "a.zip", "same")},
		"d":    {listed("b", "b.zip", "same")},
	}, nil)
	if got != "get Other/b.zip; move 056 Rewards/a.zip>Category/a.zip; left out 0" {
		t.Fatal(got)
	}
}

func TestWithoutTheOptionEveryListedFileIsDownloaded(t *testing.T) {
	directory := t.TempDir()
	have(t, directory, "models/056 Rewards/helmet.zip", "helmet")
	got, _ := planOnce(t, directory, tree{
		"root": {folder("m", "057 Rewards")},
		"m":    {listed("h", "helmet.zip", "helmet")},
	}, func(job *model.JobDraft) { job.KeepOnce, job.HoldingFolders = false, nil })
	if got != "get 057 Rewards/helmet.zip; left out 0" {
		t.Fatal(got)
	}
}

func TestTheHoldingFolderPatternIsTheJobs(t *testing.T) {
	directory := t.TempDir()
	have(t, directory, "models/Monthly/helmet.zip", "helmet")
	got, _ := planOnce(t, directory, tree{
		"root": {folder("c", "Category")},
		"c":    {listed("h", "helmet.zip", "helmet")},
	}, func(job *model.JobDraft) { job.HoldingFolders = []string{"Monthly"} })
	if got != "move Monthly/helmet.zip>Category/helmet.zip; left out 0" {
		t.Fatal(got)
	}
}

// A file without a checksum from the source cannot be proved the same as anything.
func TestAFileWithoutAChecksumIsDownloaded(t *testing.T) {
	directory := t.TempDir()
	have(t, directory, "models/056 Rewards/guide.pdf", "guide")
	got, _ := planOnce(t, directory, tree{
		"root": {folder("m", "057 Rewards")},
		"m":    {{ID: "g", Name: "guide.pdf", MIME: "application/pdf", Size: "5"}},
	}, nil)
	if got != "get 057 Rewards/guide.pdf; left out 0" {
		t.Fatal(got)
	}
}
