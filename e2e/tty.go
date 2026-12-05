// Package e2e drives the built icebath program in a real terminal window on a fresh computer.
package e2e

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nickheyer/icebath/v2/pkg/term"
)

// seatEnv is the variable that makes this program act as the first process on a fresh computer.
const seatEnv = "ICEBATH_E2E_SEAT"

// providerAddress is the address the fresh computer's model server answers on.
const providerAddress = "127.0.0.1:9321"

// Seat is one terminal window on its own display, with the program running in it.
type Seat struct {
	dir     string
	display *exec.Cmd
	window  *exec.Cmd
	frame   []byte
	pixels  int
	screen  image.Point
	area    image.Rectangle
	tty     *os.File
	said    []string
	Cols    int
	Rows    int

	mu      sync.Mutex
	emu     *term.Emulator
	pty     *os.File
	program *exec.Cmd
	done    chan struct{}
	wrote   atomic.Int64
	sent    atomic.Int64
	held    []byte
}

var spawner = sync.OnceValue(func() chan func() {
	work := make(chan func())
	go func() {
		runtime.LockOSThread()
		for do := range work {
			do()
		}
	}()
	return work
})

// spawn starts the command from one thread that never ends, because a child that dies with its parent dies with the thread that started it.
func spawn(cmd *exec.Cmd) error {
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
	failed := make(chan error)
	spawner() <- func() { failed <- cmd.Start() }
	return <-failed
}

// Tools lists the programs a seat needs that this computer lacks.
func Tools() []string {
	var missing []string
	for _, name := range []string{"Xvfb", "konsole", "dbus-run-session", "bwrap", "fc-match", "cp", "make"} {
		if _, err := exec.LookPath(name); err != nil {
			missing = append(missing, name)
		}
	}
	return missing
}

// OpenSeat starts a display and a terminal window that fills it, and measures the window's grid.
func OpenSeat(dir string, width, height int) (*Seat, error) {
	s := &Seat{dir: dir, screen: image.Pt(width, height)}
	for _, part := range []string{"fb", "home", "run"} {
		if err := os.MkdirAll(filepath.Join(dir, part), 0o700); err != nil {
			return nil, err
		}
	}
	cookie := make([]byte, 16)
	rand.Read(cookie)
	authority := filepath.Join(dir, "xauthority")
	if err := os.WriteFile(authority, xauthority(cookie), 0o600); err != nil {
		return nil, err
	}
	number, err := s.serve(authority)
	if err != nil {
		s.Close()
		return nil, err
	}
	env := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + filepath.Join(dir, "home"), "LANG=C.UTF-8", "DISPLAY=:" + strconv.Itoa(number),
		"XAUTHORITY=" + authority, "XDG_RUNTIME_DIR=" + filepath.Join(dir, "run"), "QT_QPA_PLATFORM=xcb", "QT_SCALE_FACTOR=1",
		"QT_AUTO_SCREEN_SCALE_FACTOR=0", "QT_FONT_DPI=96", "QT_STYLE_OVERRIDE=Fusion",
	}
	if err := s.open(env, number, cookie); err != nil {
		s.Close()
		return nil, err
	}
	go s.answers()
	return s, nil
}

// serve starts the display and maps its picture.
func (s *Seat) serve(authority string) (int, error) {
	read, write, err := os.Pipe()
	if err != nil {
		return 0, err
	}
	defer read.Close()
	log, err := os.Create(filepath.Join(s.dir, "display.log"))
	if err != nil {
		return 0, err
	}
	defer log.Close()
	s.display = exec.Command("Xvfb", "-displayfd", "3", "-screen", "0", fmt.Sprintf("%dx%dx24", s.screen.X, s.screen.Y), "-fbdir",
		filepath.Join(s.dir, "fb"), "-auth", authority, "-nolisten", "tcp", "-nocursor", "-noreset", "-dpi", "96")
	s.display.Stdout, s.display.Stderr, s.display.ExtraFiles = log, log, []*os.File{write}
	s.display.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err = spawn(s.display)
	write.Close()
	if err != nil {
		return 0, err
	}
	read.SetReadDeadline(time.Now().Add(20 * time.Second))
	var said []byte
	for !bytes.HasSuffix(said, []byte("\n")) {
		part := make([]byte, 16)
		n, err := read.Read(part)
		if err != nil {
			return 0, fmt.Errorf("Xvfb did not start. Its output is in %s", log.Name())
		}
		said = append(said, part[:n]...)
	}
	number, err := strconv.Atoi(strings.TrimSpace(string(said)))
	if err != nil {
		return 0, err
	}
	path := filepath.Join(s.dir, "fb", "Xvfb_screen0")
	var file *os.File
	if !wait(10*time.Second, func() bool {
		info, err := os.Stat(path)
		return err == nil && info.Size() > 100
	}) {
		return 0, fmt.Errorf("Xvfb did not write %s", path)
	}
	if file, err = os.Open(path); err != nil {
		return 0, err
	}
	defer file.Close()
	info, _ := file.Stat()
	if s.frame, err = unix.Mmap(int(file.Fd()), 0, int(info.Size()), unix.PROT_READ, unix.MAP_SHARED); err != nil {
		return 0, err
	}
	head := make([]uint32, 25)
	binary.Read(bytes.NewReader(s.frame[:100]), binary.BigEndian, head)
	s.pixels = int(head[0] + head[19]*12)
	if int(head[4]) != s.screen.X || int(head[5]) != s.screen.Y || head[11] != 32 || int(head[12]) != s.screen.X*4 || head[7] != 0 {
		return 0, fmt.Errorf("Xvfb draws a picture this program can't read: %v", head)
	}
	return number, nil
}

// seated is the command line the terminal window runs, which reports its terminal device and environment and then waits.
const seated = `env -0 SEAT="$(tty)" >"$0.part" && mv "$0.part" "$0" && exec sleep infinity`

// open starts the terminal window, takes over its terminal device, and measures its grid.
func (s *Seat) open(env []string, number int, cookie []byte) error {
	plain := filepath.Join(s.dir, "plain")
	base := exec.Command("/bin/sh", "-c", seated[:strings.Index(seated, " && exec")], plain)
	base.Env, base.Dir = env, filepath.Join(s.dir, "home")
	if err := base.Run(); err != nil {
		return err
	}
	font, err := exec.Command("fc-match", "-f", "%{family[0]}", "JetBrainsMono Nerd Font Mono,Hack Nerd Font Mono,monospace").Output()
	if err != nil {
		return err
	}
	seat := filepath.Join(s.dir, "seat")
	log, err := os.Create(filepath.Join(s.dir, "window.log"))
	if err != nil {
		return err
	}
	defer log.Close()
	words := []string{"--", "konsole", "--separate", "--hide-menubar", "--hide-toolbars", "--hide-tabbar", "--notransparency", "--geometry",
		fmt.Sprintf("%dx%d+0+0", s.screen.X, s.screen.Y)}
	for _, property := range []string{"Font=" + string(font) + ",10.5,-1,5,400,0,0,0,0,0,0,0,0,0,0,1", "ScrollBarPosition=2", "TerminalMargin=0",
		"TerminalCenter=false", "BlinkingCursorEnabled=false", "BlinkingTextEnabled=false", "BellMode=3", "HistoryMode=0", "DimWhenInactive=false",
		"ShowTerminalSizeHint=false", "LineSpacing=0", "BoldIntense=true", "AntiAliasFonts=true", "FlowControlEnabled=false"} {
		words = append(words, "-p", property)
	}
	s.window = exec.Command("dbus-run-session", append(words, "-e", "/bin/sh", "-c", seated, seat)...)
	s.window.Env, s.window.Dir, s.window.Stdout, s.window.Stderr = env, filepath.Join(s.dir, "home"), log, log
	s.window.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := spawn(s.window); err != nil {
		return err
	}
	if !wait(30*time.Second, func() bool { _, err := os.Stat(seat); return err == nil }) {
		return fmt.Errorf("konsole did not start. Its output is in %s", log.Name())
	}
	before, after := environment(plain), environment(seat)
	for name, value := range after {
		if before[name] != value && name != "SEAT" && !strings.HasPrefix(name, "DBUS_") {
			s.said = append(s.said, name+"="+value)
		}
	}
	if s.tty, err = os.OpenFile(after["SEAT"], os.O_RDWR|unix.O_NOCTTY, 0); err != nil {
		return err
	}
	fd := int(s.tty.Fd())
	raw, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return err
	}
	raw.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	raw.Oflag &^= unix.OPOST
	raw.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	raw.Cflag = raw.Cflag&^(unix.CSIZE|unix.PARENB) | unix.CS8
	raw.Cc[unix.VMIN], raw.Cc[unix.VTIME] = 1, 0
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, raw); err != nil {
		return err
	}
	if !wait(15*time.Second, func() bool { return focus(number, cookie) == nil }) {
		return fmt.Errorf("konsole did not show a window. Its output is in %s", log.Name())
	}
	return s.measure()
}

// environment reads the variables a seated command line reported.
func environment(path string) map[string]string {
	data, _ := os.ReadFile(path)
	found := map[string]string{}
	for _, each := range strings.Split(string(data), "\x00") {
		if name, value, ok := strings.Cut(each, "="); ok {
			found[name] = value
		}
	}
	return found
}

// measure paints the window's grid in one color and finds the rectangle that color fills in the display's picture.
func (s *Seat) measure() error {
	var size *unix.Winsize
	var since time.Time
	if !wait(15*time.Second, func() bool {
		now, err := unix.IoctlGetWinsize(int(s.tty.Fd()), unix.TIOCGWINSZ)
		if err != nil || now.Col == 0 {
			return false
		}
		if size == nil || *now != *size {
			size, since = now, time.Now()
		}
		return time.Since(since) > 400*time.Millisecond
	}) {
		return errors.New("konsole's window did not settle on a size")
	}
	s.Cols, s.Rows = int(size.Col), int(size.Row)
	s.tty.WriteString("\x1b[?25l\x1b[48;2;255;0;255m\x1b[2J")
	defer s.tty.WriteString("\x1bc")
	painted := func() bool {
		s.area = image.Rectangle{}
		count := 0
		for y := range s.screen.Y {
			row := s.frame[s.pixels+y*s.screen.X*4:]
			for x := range s.screen.X {
				if row[x*4] == 255 && row[x*4+1] == 0 && row[x*4+2] == 255 {
					s.area = s.area.Union(image.Rect(x, y, x+1, y+1))
					count++
				}
			}
		}
		return count > 0 && count == s.area.Dx()*s.area.Dy() && s.area.Dx()%s.Cols == 0 && s.area.Dy()%s.Rows == 0
	}
	if !wait(10*time.Second, painted) {
		return fmt.Errorf("konsole's %dx%d grid could not be found in the picture: %v", s.Cols, s.Rows, s.area)
	}
	return nil
}

// xauthority is the file that lets a program holding the cookie onto the display.
func xauthority(cookie []byte) []byte {
	name := "MIT-MAGIC-COOKIE-1"
	entry := []byte{0xff, 0xff, 0, 0, 0, 0, 0, byte(len(name))}
	entry = append(entry, name...)
	entry = append(entry, 0, byte(len(cookie)))
	return append(entry, cookie...)
}

// focus gives the keyboard to the largest window on the display, so the terminal draws a focused window's cursor.
func focus(number int, cookie []byte) error {
	conn, err := net.Dial("unix", "/tmp/.X11-unix/X"+strconv.Itoa(number))
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	pad := func(data []byte) []byte { return append(data, make([]byte, (4-len(data)%4)%4)...) }
	name := []byte("MIT-MAGIC-COOKIE-1")
	hello := []byte{'l', 0, 11, 0, 0, 0, byte(len(name)), 0, byte(len(cookie)), 0, 0, 0}
	conn.Write(append(append(hello, pad(name)...), pad(bytes.Clone(cookie))...))
	head := make([]byte, 8)
	if _, err := io.ReadFull(conn, head); err != nil {
		return err
	}
	body := make([]byte, 4*int(binary.LittleEndian.Uint16(head[6:])))
	if _, err := io.ReadFull(conn, body); err != nil || head[0] != 1 {
		return fmt.Errorf("the display refused the connection: %v", err)
	}
	vendor, formats := int(binary.LittleEndian.Uint16(body[16:])), int(body[21])
	root := binary.LittleEndian.Uint32(body[32+(vendor+3)/4*4+8*formats:])
	ask := func(code, detail byte, window uint32, more ...uint32) ([]byte, error) {
		request := binary.LittleEndian.AppendUint32([]byte{code, detail, byte(2 + len(more)), 0}, window)
		for _, word := range more {
			request = binary.LittleEndian.AppendUint32(request, word)
		}
		conn.Write(request)
		if code == 42 {
			return nil, nil
		}
		for {
			packet := make([]byte, 32)
			if _, err := io.ReadFull(conn, packet); err != nil {
				return nil, err
			}
			switch packet[0] {
			case 0:
				return nil, fmt.Errorf("the display refused request %d", code)
			case 1:
				rest := make([]byte, 4*binary.LittleEndian.Uint32(packet[4:]))
				_, err := io.ReadFull(conn, rest)
				return append(packet, rest...), err
			}
		}
	}
	tree, err := ask(15, 0, root)
	if err != nil {
		return err
	}
	var largest uint32
	var most int
	for i := range int(binary.LittleEndian.Uint16(tree[16:])) {
		window := binary.LittleEndian.Uint32(tree[32+4*i:])
		attributes, err := ask(3, 0, window)
		if err != nil || attributes[26] != 2 {
			continue
		}
		geometry, err := ask(14, 0, window)
		if err != nil {
			continue
		}
		if area := int(binary.LittleEndian.Uint16(geometry[16:])) * int(binary.LittleEndian.Uint16(geometry[18:])); area > most {
			largest, most = window, area
		}
	}
	if largest == 0 {
		return errors.New("the display does not show any windows")
	}
	ask(42, 1, largest, 0)
	_, err = ask(14, 0, root)
	return err
}

// answers passes the terminal window's answers and keys to the program.
func (s *Seat) answers() {
	data := make([]byte, 1<<16)
	for {
		n, err := s.tty.Read(data)
		if err != nil {
			return
		}
		debugTrace(s.dir, "window %q", data[:n])
		s.mu.Lock()
		pty := s.pty
		s.mu.Unlock()
		if pty != nil {
			pty.Write(data[:n])
		}
	}
}

var (
	blinks  = regexp.MustCompile(`\x1b\[([0135]?) q|\x1b\[\?12h`)
	partial = regexp.MustCompile(`\x1b(\[[0-9;?]*( )?)?$`)
)

// steady rewrites the program's output so the cursor it asks for does not blink, which keeps two pictures of one screen equal.
func (s *Seat) steady(data []byte) []byte {
	data = append(s.held, data...)
	s.held = nil
	if cut := partial.FindIndex(data); cut != nil {
		s.held = bytes.Clone(data[cut[0]:])
		data = data[:cut[0]]
	}
	return blinks.ReplaceAllFunc(data, func(found []byte) []byte {
		if found[len(found)-1] == 'h' {
			return []byte("\x1b[?12l")
		}
		shape := map[byte]byte{'[': '2', '0': '2', '1': '2', '3': '4', '5': '6'}[found[len(found)-3]]
		return []byte{0x1b, '[', shape, ' ', 'q'}
	})
}

// Run starts the program on the computer in this seat's terminal, and returns the listener for the computer's model server.
func (s *Seat) Run(m *Machine, program ...string) (net.Listener, error) {
	s.Stop()
	s.tty.WriteString("\x1bc")
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	ours, theirs := os.NewFile(uintptr(pair[0]), "seat"), os.NewFile(uintptr(pair[1]), "seat")
	defer ours.Close()
	log, err := os.OpenFile(filepath.Join(s.dir, "program.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	cmd, err := m.command(program)
	if err != nil {
		return nil, err
	}
	cmd.Env = append(append(cmd.Env, s.said...), fmt.Sprintf("%s=3,%d,%d,%d,%d,%s", seatEnv, s.Cols, s.Rows, s.area.Dx(), s.area.Dy(), providerAddress))
	cmd.Stdout, cmd.Stderr, cmd.ExtraFiles = log, log, []*os.File{theirs}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	err = spawn(cmd)
	theirs.Close()
	if err != nil {
		return nil, err
	}
	fail := func(err error) (net.Listener, error) {
		cmd.Process.Kill()
		cmd.Wait()
		return nil, fmt.Errorf("the program did not take its seat: %w. Its output is in %s", err, log.Name())
	}
	link, err := net.FileConn(ours)
	if err != nil {
		return fail(err)
	}
	defer link.Close()
	link.SetDeadline(time.Now().Add(20 * time.Second))
	word, rights := make([]byte, 1), make([]byte, unix.CmsgSpace(8))
	_, n, _, _, err := link.(*net.UnixConn).ReadMsgUnix(word, rights)
	if err != nil {
		return fail(err)
	}
	messages, err := unix.ParseSocketControlMessage(rights[:n])
	if err != nil || len(messages) != 1 {
		return fail(errors.New("it did not send its terminal"))
	}
	fds, err := unix.ParseUnixRights(&messages[0])
	if err != nil || len(fds) != 2 {
		return fail(errors.New("it did not send its terminal"))
	}
	unix.SetNonblock(fds[0], true)
	socket := os.NewFile(uintptr(fds[1]), "provider")
	listener, err := net.FileListener(socket)
	socket.Close()
	if err != nil {
		return fail(err)
	}
	s.mu.Lock()
	s.emu, s.pty, s.program, s.done, s.held = term.New(s.Cols, s.Rows, term.Options{}), os.NewFile(uintptr(fds[0]), "pty"), cmd, make(chan struct{}), nil
	emu, pty, done := s.emu, s.pty, s.done
	s.mu.Unlock()
	s.wrote.Store(time.Now().UnixNano())
	go func() {
		data := make([]byte, 1<<16)
		for {
			n, err := pty.Read(data)
			if n > 0 {
				emu.Write(data[:n])
				debugTrace(s.dir, "program %.400q", data[:n])
				s.tty.Write(s.steady(data[:n]))
				s.wrote.Store(time.Now().UnixNano())
			}
			if err != nil {
				break
			}
		}
		cmd.Wait()
		close(done)
	}()
	return listener, nil
}

// Stop ends the program: it hangs up the terminal, then kills what is left.
func (s *Seat) Stop() {
	s.mu.Lock()
	pty, cmd, done := s.pty, s.program, s.done
	s.pty, s.program = nil, nil
	s.mu.Unlock()
	if cmd == nil {
		return
	}
	pty.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		cmd.Process.Kill()
		<-done
	}
}

// Running reports whether the program has not ended.
func (s *Seat) Running() bool {
	s.mu.Lock()
	done := s.done
	s.mu.Unlock()
	if done == nil {
		return false
	}
	select {
	case <-done:
		return false
	default:
		return true
	}
}

// Send writes bytes to the program's terminal input.
func (s *Seat) Send(data []byte) {
	s.mu.Lock()
	pty := s.pty
	s.mu.Unlock()
	if pty != nil && len(data) > 0 {
		s.sent.Store(time.Now().UnixNano())
		debugTrace(s.dir, "sent %q", data)
		pty.Write(data)
	}
}

// Emulator returns the program's screen model.
func (s *Seat) Emulator() *term.Emulator {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.emu
}

// Quiet reports whether the program has been silent for the quiet time, and has had the answer time since its last input.
func (s *Seat) Quiet(quiet, answer time.Duration) bool {
	now, wrote, sent := time.Now().UnixNano(), s.wrote.Load(), s.sent.Load()
	return now-wrote >= int64(quiet) && (wrote >= sent || now-sent >= int64(answer))
}

// Ignored reports whether the program has written nothing since its last input, for at least the given time.
func (s *Seat) Ignored(since time.Duration) bool {
	sent := s.sent.Load()
	return s.wrote.Load() < sent && time.Now().UnixNano()-sent >= int64(since)
}

// Grab copies the terminal grid's picture.
func (s *Seat) Grab() *image.RGBA {
	picture := image.NewRGBA(image.Rect(0, 0, s.area.Dx(), s.area.Dy()))
	for y := range s.area.Dy() {
		from := s.frame[s.pixels+((s.area.Min.Y+y)*s.screen.X+s.area.Min.X)*4:]
		to := picture.Pix[y*picture.Stride:]
		for x := range s.area.Dx() {
			to[x*4], to[x*4+1], to[x*4+2], to[x*4+3] = from[x*4+2], from[x*4+1], from[x*4], 255
		}
	}
	return picture
}

// Close ends the program, the terminal window and the display.
func (s *Seat) Close() {
	s.Stop()
	if s.tty != nil {
		s.tty.Close()
	}
	for _, cmd := range []*exec.Cmd{s.window, s.display} {
		if cmd != nil && cmd.Process != nil {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
			ended := make(chan struct{})
			go func() { cmd.Wait(); close(ended) }()
			select {
			case <-ended:
			case <-time.After(3 * time.Second):
				syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				<-ended
			}
		}
	}
	if s.frame != nil {
		unix.Munmap(s.frame)
		s.frame = nil
	}
}

func wait(limit time.Duration, done func() bool) bool {
	for deadline := time.Now().Add(limit); ; time.Sleep(20 * time.Millisecond) {
		if done() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// Machine is a fresh computer: an empty home folder, the program installed, one user, and no network but its own.
type Machine struct {
	dir    string
	kept   string
	binary string
	User   string
	Host   string
}

// NewMachine describes a computer kept in dir, which saves its states under kept and runs the program built at binary.
func NewMachine(dir, kept, binary string) *Machine {
	return &Machine{dir: dir, kept: kept, binary: binary, User: "user", Host: "computer"}
}

// Home is the user's home folder as programs on the computer see it.
func (m *Machine) Home() string { return "/home/" + m.User }

// Fresh makes the computer new: the home folder a new account starts with, and the program installed.
func (m *Machine) Fresh() error {
	if err := scrub(m.dir); err != nil {
		return err
	}
	for _, part := range []string{"home", "local/bin", "etc"} {
		if err := os.MkdirAll(filepath.Join(m.dir, part), 0o755); err != nil {
			return err
		}
	}
	if _, err := os.Stat("/etc/skel"); err == nil {
		if err := copyTree("/etc/skel", filepath.Join(m.dir, "home")); err != nil {
			return err
		}
	}
	return exec.Command("cp", "--reflink=auto", m.binary, filepath.Join(m.dir, "local/bin/icebath")).Run()
}

// Keep saves the computer's files under a name.
func (m *Machine) Keep(name string) error {
	to := filepath.Join(m.kept, name)
	if err := scrub(to); err != nil {
		return err
	}
	for _, part := range []string{"home", "local"} {
		if err := os.MkdirAll(filepath.Join(to, part), 0o755); err != nil {
			return err
		}
		if err := copyTree(filepath.Join(m.dir, part), filepath.Join(to, part)); err != nil {
			return err
		}
	}
	return nil
}

// Restore replaces the computer's files with the files kept under the name. The installed program is copied only when it changed.
func (m *Machine) Restore(name string) error {
	from := filepath.Join(m.kept, name)
	if err := os.MkdirAll(filepath.Join(m.dir, "etc"), 0o755); err != nil {
		return err
	}
	for _, part := range []string{"home", "local"} {
		to := filepath.Join(m.dir, part)
		was, err := os.Stat(filepath.Join(from, "local/bin/icebath"))
		now, missing := os.Stat(filepath.Join(to, "bin/icebath"))
		if part == "local" && err == nil && missing == nil && was.Size() == now.Size() && was.ModTime().Equal(now.ModTime()) {
			continue
		}
		if err := scrub(to); err != nil {
			return err
		}
		if err := os.MkdirAll(to, 0o755); err != nil {
			return err
		}
		if err := copyTree(filepath.Join(from, part), to); err != nil {
			return err
		}
	}
	return nil
}

func copyTree(from, to string) error {
	if out, err := exec.Command("cp", "-a", "--reflink=auto", from+"/.", to+"/").CombinedOutput(); err != nil {
		return fmt.Errorf("%s was not copied to %s: %s", from, to, out)
	}
	return nil
}

// scrub removes a folder, including folders the program left without write permission.
func scrub(dir string) error {
	filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			os.Chmod(path, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

// command builds the computer around the program: this computer's system folders, read-only, with a separate home folder, user list,
// name, process list and network. The program starts through Seated, which is this program itself.
func (m *Machine) command(program []string) (*exec.Cmd, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	uid, gid := strconv.Itoa(os.Getuid()), strconv.Itoa(os.Getgid())
	files := map[string]string{
		"passwd":   "root:x:0:0::/root:/bin/bash\n" + m.User + ":x:" + uid + ":" + gid + "::" + m.Home() + ":/bin/bash\nnobody:x:65534:65534::/:/usr/bin/nologin\n",
		"group":    "root:x:0:\n" + m.User + ":x:" + gid + ":\nnobody:x:65534:\n",
		"hostname": m.Host + "\n",
		"hosts":    "127.0.0.1 localhost " + m.Host + "\n::1 localhost " + m.Host + "\n",
	}
	words := []string{"--die-with-parent", "--unshare-user", "--uid", uid, "--gid", gid, "--unshare-pid", "--unshare-ipc", "--unshare-uts",
		"--unshare-net", "--unshare-cgroup-try", "--hostname", m.Host}
	entries, err := os.ReadDir("/")
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		path := "/" + entry.Name()
		switch entry.Name() {
		case "home", "root", "mnt", "media", "srv", "boot", "efi", "lost+found", "proc", "dev", "tmp", "run":
			continue
		}
		if target, err := os.Readlink(path); err == nil {
			words = append(words, "--symlink", target, path)
		} else if entry.IsDir() {
			words = append(words, "--ro-bind", path, path)
		}
	}
	session := "/run/user/" + uid
	words = append(words, "--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp", "--tmpfs", "/run", "--tmpfs", "/home", "--tmpfs", "/root",
		"--tmpfs", "/var/tmp", "--dir", session, "--chmod", "0700", session, "--bind", filepath.Join(m.dir, "home"), m.Home(),
		"--bind", filepath.Join(m.dir, "local"), "/usr/local", "--ro-bind", self, "/run/seat")
	for name, text := range files {
		path := filepath.Join(m.dir, "etc", name)
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			return nil, err
		}
		words = append(words, "--ro-bind", path, "/etc/"+name)
	}
	if _, err := os.Stat("/etc/icebath"); err == nil {
		words = append(words, "--tmpfs", "/etc/icebath")
	}
	cmd := exec.Command("bwrap", append(append(words, "--chdir", m.Home(), "--", "/run/seat"), program...)...)
	cmd.Env = []string{"HOME=" + m.Home(), "USER=" + m.User, "LOGNAME=" + m.User, "SHELL=/bin/bash", "LANG=en_US.UTF-8",
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/bin", "XDG_RUNTIME_DIR=" + session}
	return cmd, nil
}

// Seated runs as the first process on a fresh computer when the seat variable is set: it opens the program's terminal and the
// listening socket for the computer's model server, passes both out to the seat, and becomes the program. It returns when the variable is unset.
func Seated() {
	said := os.Getenv(seatEnv)
	if said == "" {
		return
	}
	fail := func(err error) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	parts := strings.Split(said, ",")
	var numbers [5]int
	for i := range numbers {
		numbers[i], _ = strconv.Atoi(parts[i])
	}
	listener, err := net.Listen("tcp", parts[5])
	if err != nil {
		fail(err)
	}
	socket, err := listener.(*net.TCPListener).File()
	if err != nil {
		fail(err)
	}
	master, slave, err := term.OpenPty()
	if err != nil {
		fail(err)
	}
	size := &unix.Winsize{Col: uint16(numbers[1]), Row: uint16(numbers[2]), Xpixel: uint16(numbers[3]), Ypixel: uint16(numbers[4])}
	if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, size); err != nil {
		fail(err)
	}
	if err := unix.Sendmsg(numbers[0], []byte{0}, unix.UnixRights(int(master.Fd()), int(socket.Fd())), nil, 0); err != nil {
		fail(err)
	}
	if _, err := unix.Setsid(); err != nil {
		fail(err)
	}
	if err := unix.IoctlSetInt(int(slave.Fd()), unix.TIOCSCTTY, 0); err != nil {
		fail(err)
	}
	for fd := range 3 {
		if err := unix.Dup3(int(slave.Fd()), fd, 0); err != nil {
			fail(err)
		}
	}
	path, err := exec.LookPath(os.Args[1])
	if err != nil {
		fail(err)
	}
	os.Unsetenv(seatEnv)
	unix.Close(numbers[0])
	fail(unix.Exec(path, os.Args[1:], os.Environ()))
}

func debugTrace(dir, format string, args ...any) {
	file, err := os.OpenFile(filepath.Join(dir, "trace.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer file.Close()
	fmt.Fprintf(file, time.Now().Format("15:04:05.000 ")+format+"\n", args...)
}
