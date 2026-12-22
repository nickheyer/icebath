package audio

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
)

// finishing returns a finish callback and the channel its reports arrive on.
func finishing() (func(time.Duration, bool), chan bool) {
	reports := make(chan bool, 4)
	return func(_ time.Duration, cut bool) { reports <- cut }, reports
}

// report waits for one finish report.
func report(t *testing.T, reports chan bool) bool {
	t.Helper()
	select {
	case cut := <-reports:
		return cut
	case <-time.After(5 * time.Second):
		t.Fatal("the clip never reported that it finished")
		return false
	}
}

func TestPlayerReportsAnEmptyClip(t *testing.T) {
	p := NewPlayer(nil, nil)
	defer p.Close()
	for _, format := range []string{"pcm", "mp3"} {
		if err := p.Clip(format, 16000); err != nil {
			t.Fatal(err)
		}
		finish, reports := finishing()
		p.End(finish)
		if cut := report(t, reports); cut {
			t.Fatalf("an empty %s clip reported a cut", format)
		}
	}
}

func TestPlayerCutStopsTheClip(t *testing.T) {
	p := NewPlayer(nil, nil)
	defer p.Close()
	if err := p.Clip("pcm", 16000); err != nil {
		t.Fatal(err)
	}
	p.Cut()
	if err := p.Write([]byte{1, 0, 2, 0}); !errors.Is(err, ErrCut) {
		t.Fatalf("Write after Cut = %v, want ErrCut", err)
	}
	finish, reports := finishing()
	p.End(finish)
	if cut := report(t, reports); !cut {
		t.Fatal("a cut clip reported that it played to the end")
	}
	if p.Playing() {
		t.Fatal("Playing() after a cut")
	}
}

func TestPlayerRefusesWritesWithoutAClipAndAfterClose(t *testing.T) {
	p := NewPlayer(nil, nil)
	if err := p.Write([]byte{1, 0}); err == nil {
		t.Fatal("Write before any clip succeeded")
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if err := p.Clip("pcm", 16000); !errors.Is(err, ErrCut) {
		t.Fatalf("Clip after Close = %v, want ErrCut", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("a second Close = %v", err)
	}
}

func TestPositionTellsWhatSounded(t *testing.T) {
	const latency = 100 * time.Millisecond
	at := &position{rate: 1000}
	samples := make([]int16, 200)
	for i := range samples {
		samples[i] = int16(i)
	}
	at.took(samples, latency)
	at.wrote = time.Now().Add(-30 * time.Millisecond)
	if got := at.audible(latency); got < 130*time.Millisecond || got > 180*time.Millisecond {
		t.Fatalf("30 ms after a stream with 100 ms of latency took 200 ms, %v sounded, want about 130 ms", got)
	}
	at.wrote = time.Now().Add(-time.Second)
	if got := at.audible(latency); got != 200*time.Millisecond {
		t.Fatalf("long after the last write %v sounded, want all 200 ms the stream took", got)
	}
	at.wrote, at.sure = time.Now(), 180*time.Millisecond
	if got := at.audible(latency); got != 180*time.Millisecond {
		t.Fatalf("after the stream ran dry %v sounded, want the 180 ms that sounded for certain", got)
	}

	// A stream that failed may have dropped the last 100 ms, which play again from where the clip was heard.
	at.sure = 0
	lost := at.lost(latency)
	if len(lost) < 98 || len(lost) > 100 || lost[len(lost)-1] != 199 || int(lost[0]) != 200-len(lost) || at.written != 200-len(lost) ||
		at.sure != span(at.written, at.rate) {
		t.Fatalf("lost %d samples from %v, the clip back at sample %d with %v sure; want the last 100 samples or so, from where it was heard",
			len(lost), lost[:min(1, len(lost))], at.written, at.sure)
	}

	// The samples kept for a failure are about what the stream can hold.
	at = &position{rate: 1000}
	for range 50 {
		at.took(make([]int16, 20), latency)
	}
	if len(at.recent) < 140 || len(at.recent) > 280 || at.written != 1000 {
		t.Fatalf("kept %d of %d samples written, want between 140 and 280", len(at.recent), at.written)
	}
}

// fakePlayers puts player programs that play nothing on PATH, in front of every one this system would try, each running for at least
// seconds.
func fakePlayers(t *testing.T, seconds int) {
	t.Helper()
	if wsl() {
		t.Skip("WSL plays through powershell.exe before any player program the test stands in for")
	}
	dir := t.TempDir()
	for _, name := range []string{"play-audio", "mpv", "pw-play", "paplay", "ffplay", "aplay", "afplay"} {
		script, file := "#!/bin/sh\nexec sleep "+strconv.Itoa(seconds)+"\n", filepath.Join(dir, name)
		if runtime.GOOS == "windows" {
			// ping waits a second between echoes, so two echoes more than seconds last longer than seconds.
			script, file = "@ping -n "+strconv.Itoa(seconds+2)+" 127.0.0.1 >nul\r\n", file+".cmd"
		}
		if err := os.WriteFile(file, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestPlayerFollowsAFileAPlayerProgramPlays(t *testing.T) {
	fakePlayers(t, 1)
	p := NewPlayer(nil, nil)
	defer p.Close()
	if err := p.Clip("mp3", 0); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var told []time.Duration
	late := false
	ended := false
	p.Follow(func(played time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		late = late || ended
		told = append(told, played)
	})
	if err := p.Write([]byte("an mp3 stand-in")); err != nil {
		t.Fatal(err)
	}
	type finished struct {
		played time.Duration
		cut    bool
	}
	end := make(chan finished, 1)
	p.End(func(played time.Duration, cut bool) {
		mu.Lock()
		ended = true
		mu.Unlock()
		end <- finished{played, cut}
	})
	var got finished
	select {
	case got = <-end:
	case <-time.After(30 * time.Second):
		t.Fatal("the clip never ended")
	}
	mu.Lock()
	defer mu.Unlock()
	if got.cut || got.played < time.Second {
		t.Fatalf("the clip ended after %v, cut %t; want the whole second the program played", got.played, got.cut)
	}
	if len(told) == 0 || !slices.IsSorted(told) || len(slices.Compact(slices.Clone(told))) != len(told) || told[len(told)-1] > got.played {
		t.Fatalf("progress told %v, want what sounded rising while the program played, never past the %v of the end", told, got.played)
	}
	if late {
		t.Fatal("progress was told after the clip ended")
	}
}

func TestPlayerCutStopsAPlayerProgram(t *testing.T) {
	fakePlayers(t, 3)
	p := NewPlayer(nil, nil)
	defer p.Close()
	if err := p.Clip("mp3", 0); err != nil {
		t.Fatal(err)
	}
	playing := make(chan struct{}, 1)
	p.Follow(func(time.Duration) {
		select {
		case playing <- struct{}{}:
		default:
		}
	})
	if err := p.Write([]byte("an mp3 stand-in")); err != nil {
		t.Fatal(err)
	}
	finish, reports := finishing()
	p.End(finish)
	select {
	case <-playing:
	case <-time.After(10 * time.Second):
		t.Fatal("the program never started playing")
	}
	p.Cut()
	if cut := report(t, reports); !cut {
		t.Fatal("a clip cut while its program played reported that it played to the end")
	}
}

func TestSpan(t *testing.T) {
	if got := span(24000, 24000); got != time.Second {
		t.Fatalf("span(24000, 24000) = %v, want one second", got)
	}
	if got := span(10, 0); got != 10*time.Second {
		t.Fatalf("span with no rate = %v, want each sample counted as a second", got)
	}
}
