package logs

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/logx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Folder of the stamps of the processes running now, in the logs folder of the icebath folder
const runningFolder = "running"

// File of the processes that ended without stopping, in the logs folder of the icebath folder, and how many it keeps
const (
	exitsFile = "exits.json"
	exitsKept = 20
)

// What an icebath process is, as its stamp says
const (
	asServer = "server"
	asWindow = "window"
)

// An icebath process as its stamp says it while it runs, and once it was found to have ended without stopping
type Exit struct {
	PID int `json:"pid"`
	// server for icebath server, window for the app or a command
	Purpose string `json:"purpose"`
	Version string `json:"version"`
	// Profile it worked on, empty for icebath server
	Profile string    `json:"profile,omitempty"`
	Started time.Time `json:"started"`
	// When it was found gone without having stopped, zero while it runs
	Found time.Time `json:"found,omitzero"`
	// The runtime wrote crash.log after it started, which holds what it said as it died
	Crashed bool `json:"crashed,omitempty"`
}

// This process among those running: the file of its stamp, whose lock it holds until it stops, and what it says
type stamp struct {
	file *os.File
	path string
	exit Exit
}

// Tells of each process whose stamp nobody holds any more, which ended without stopping, then stamps this one among those running and says
// it started; nil when the stamp could not be made, which the log says
func (l *Logs) begin(serving bool) *stamp {
	l.ended()
	self := Exit{PID: os.Getpid(), Purpose: asWindow, Version: install.Running().Shown(), Profile: l.config.Profile(), Started: time.Now()}
	if serving {
		self.Purpose, self.Profile = asServer, ""
	}
	log.Info().Int("pid", self.PID).Str("as", self.Purpose).Str("version", self.Version).Msg("icebath started")
	dir := filepath.Join(l.Folder(), runningFolder)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Warn().Err(err).Msg("This process can't be stamped among those running, so if it ends without stopping nothing tells of it")
		return nil
	}
	path := filepath.Join(dir, strconv.Itoa(self.PID)+"-"+strs.Random(6)+".json")
	file, ok, err := fsx.OpenLocked(path, false)
	if err != nil || !ok {
		log.Warn().Err(err).Msg("This process can't be stamped among those running, so if it ends without stopping nothing tells of it")
		return nil
	}
	logx.Adopt(path)
	data, _ := json.Marshal(self)
	file.Truncate(0)
	file.WriteAt(data, 0)
	return &stamp{file: file, path: path, exit: self}
}

// Says the process stopped, with how long it ran
func (s *stamp) end() {
	if s == nil {
		log.Info().Msg("icebath stopped")
		return
	}
	log.Info().Int("pid", s.exit.PID).Dur("ran", time.Since(s.exit.Started).Round(time.Second)).Msg("icebath stopped")
}

// Takes the stamp away and lets its lock go
func (s *stamp) release() error {
	if s == nil {
		return nil
	}
	return gone(s.file, s.path)
}

// Removes the stamp of the file while its lock is held where the system lets it, else once it is let go, and closes it
func gone(file *os.File, path string) error {
	if os.Remove(path) == nil {
		return file.Close()
	}
	err := file.Close()
	if removed := os.Remove(path); removed != nil && !os.IsNotExist(removed) {
		return removed
	}
	return err
}

// Finds the processes whose stamps nobody holds, which ended without stopping, says each in the log and keeps them in exits.json. A stamp
// never written, as of a process that died as it started, is taken away once it is a minute old
func (l *Logs) ended() {
	dir := filepath.Join(l.Folder(), runningFolder)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var crashed time.Time
	if info, err := os.Stat(l.Path(Crashes)); err == nil && info.Size() > 0 {
		crashed = info.ModTime()
	}
	var found []Exit
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		file, ok, err := fsx.OpenLocked(path, false)
		if err != nil || !ok {
			continue
		}
		data, _ := io.ReadAll(file)
		var dead Exit
		if json.Unmarshal(data, &dead) != nil || dead.PID == 0 {
			if info, err := file.Stat(); err == nil && time.Since(info.ModTime()) > time.Minute {
				gone(file, path)
			} else {
				file.Close()
			}
			continue
		}
		gone(file, path)
		dead.Found, dead.Crashed = time.Now(), crashed.After(dead.Started)
		found = append(found, dead)
		said := "An icebath " + dead.Purpose + " that started at " + dead.Started.Local().Format(time.DateTime) + " ended without stopping, " +
			"as when it is killed or the computer loses power"
		if dead.Crashed {
			said = "An icebath " + dead.Purpose + " that started at " + dead.Started.Local().Format(time.DateTime) + " crashed. crash.log " +
				"holds what it said as it died"
		}
		log.Error().Int("pid", dead.PID).Str("as", dead.Purpose).Str("version", dead.Version).Str("working_on", dead.Profile).Msg(said)
	}
	if len(found) > 0 {
		l.keep(found)
	}
}

// Adds the processes found ended to those exits.json keeps, the oldest past what it keeps dropped
func (l *Logs) keep(found []Exit) {
	path := l.Path(exitsFile)
	release, err := fsx.Lock(context.Background(), path+".lock", 5*time.Second)
	if err != nil {
		return
	}
	defer release()
	kept := l.Exits()
	for _, exit := range found {
		if !slices.ContainsFunc(kept, func(e Exit) bool { return e.PID == exit.PID && e.Started.Equal(exit.Started) }) {
			kept = append(kept, exit)
		}
	}
	slices.SortStableFunc(kept, func(a, b Exit) int { return cmp.Compare(a.Found.UnixNano(), b.Found.UnixNano()) })
	kept = kept[max(len(kept)-exitsKept, 0):]
	data, err := json.MarshalIndent(kept, "", "  ")
	if err != nil {
		return
	}
	logx.Note(path, data)
}

// The icebath processes of this icebath folder that ended without stopping, as many as are kept, the last found last
func (l *Logs) Exits() []Exit {
	data, err := os.ReadFile(l.Path(exitsFile))
	if err != nil {
		return nil
	}
	var exits []Exit
	if json.Unmarshal(data, &exits) != nil {
		return nil
	}
	return exits
}
