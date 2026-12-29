package main

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/vampiricwulf/Moombox/internal/jsworker"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
	"github.com/vampiricwulf/Moombox/internal/treeguard"
)

// The tests run no real Moombox. The test program takes its place, and that of the
// processes that a Moombox starts.

// What a stand-in finds in its environment.
const (
	audienceVariable = "STANDIN_AUDIENCE" // where it says that it is there
	customVariable   = "STANDIN_CUSTOM"   // what is odd about it, see the constants below
)

const (
	alwaysHelped = "a helper that always runs, a process that stays behind, and no recording"
	shortLived   = "ends when it gets a stream"
	stranger     = "has been running for long"
	oldRelease   = "knows no script worker"
	crashing     = "a script worker that crashes at its start"
	silent       = "a script worker that ends without a word"
	hanging      = "a script worker that says nothing and does not end"
	foreign      = "a script worker with another protocol"

	otherProtocol = "1-libquickjs-v0.14.0-9"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "-config":
			os.Exit(playMoombox(os.Args[2]))
		case wire.Arg:
			switch os.Getenv(customVariable) {
			case oldRelease:
				fmt.Fprintln(os.Stderr, "flag provided but not defined: -js-worker")
				os.Exit(2)
			case crashing: // with the exit code of a panic, which is the same
				fmt.Fprintln(os.Stderr, "panic:", secret)
				os.Exit(2)
			case silent:
				os.Exit(0)
			case foreign:
				wire.Write(os.Stdout, wire.Message{Hello: &wire.Hello{Protocol: otherProtocol}})
				os.Exit(wire.ExitOtherRelease)
			case hanging:
				here("worker")
				time.Sleep(time.Hour)
			}
			here("worker")
			if err := overhear(); err != nil {
				fmt.Fprintln(os.Stderr, "stand-in:", err)
				os.Exit(9)
			}
			os.Exit(jsworker.Main("9.9.9", os.Args))
		case "child":
			os.Exit(playChild(os.Args[2], os.Args[3]))
		}
	}
	os.Exit(treeguard.Run(m))
}

// presence is what a stand-in says about itself.
type presence struct {
	Role    string
	Folders map[string]string // where it would put its files
	Moombox []string          // the variables of Moombox's own that it got
	Finds   []string          // the programs on the desk that it could start
}

// onTheDesk are the programs that the tool finds in a test: FFmpeg, and what a Moombox of
// any release opens its dashboard with.
var onTheDesk = []string{"ffmpeg", "ffprobe", "explorer", "cmd", "reg", "xdg-open", "open"}

// desk puts them into the PATH of the tool. They are empty, and nobody ever starts one. As
// on a real PC, the first two have a folder of their own only on Windows.
func desk(t *testing.T) {
	t.Helper()
	ffmpeg, others, ext := t.TempDir(), t.TempDir(), ".exe"
	if runtime.GOOS != "windows" {
		others, ext = ffmpeg, ""
	}
	for i, name := range onTheDesk {
		folder := others
		if i < 2 {
			folder = ffmpeg
		}
		if err := os.WriteFile(filepath.Join(folder, name+ext), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", strings.Join([]string{ffmpeg, others, os.Getenv("PATH")}, string(os.PathListSeparator)))
}

// connection lasts as long as the process, however that ends.
var connection net.Conn

// here says that this process is there.
func here(role string) { connection = tell(role) }

// tell tells the test that somebody is there, and returns when the test knows.
func tell(role string) net.Conn {
	p := presence{Role: role, Folders: map[string]string{}}
	for what, folder := range map[string]func() (string, error){
		"home":     os.UserHomeDir,
		"cache":    os.UserCacheDir,
		"settings": os.UserConfigDir,
		"temp":     func() (string, error) { return os.TempDir(), nil },
		"current":  os.Getwd,
		"program":  os.Executable,
	} {
		p.Folders[what], _ = folder()
	}
	for _, v := range os.Environ() {
		if strings.Contains(strings.ToUpper(strings.SplitN(v, "=", 2)[0]), "MOOMBOX") {
			p.Moombox = append(p.Moombox, v)
		}
	}
	for _, name := range onTheDesk {
		if _, err := exec.LookPath(name); err == nil {
			p.Finds = append(p.Finds, name)
		}
	}
	c, err := net.Dial("tcp", os.Getenv(audienceVariable))
	if err == nil {
		err = json.NewEncoder(c).Encode(p)
	}
	if err == nil {
		_, err = c.Read(make([]byte, 1))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "stand-in:", err)
		os.Exit(9)
	}
	return c
}

// overhear tells the test what this script worker is asked for.
func overhear() error {
	requests, pass, err := os.Pipe()
	if err != nil {
		return err
	}
	in := bufio.NewReader(os.Stdin)
	os.Stdin = requests
	go func() {
		defer func() {
			if r := recover(); r != nil {
				fmt.Fprintln(os.Stderr, "stand-in:", r)
			}
			pass.Close()
		}()
		for {
			m, err := wire.Read(in)
			if err != nil {
				return
			}
			tell(m.Op).Close()
			if wire.Write(pass, m) != nil {
				return
			}
		}
	}()
	return nil
}

// The jobs of the stand-in. Their error is what a report must not show.
const (
	liveID, videoID = "liveliveliv", "videovideov"
	secret          = "https://rr1.example.com/videoplayback?pot=secret"
	coldTokenTakes  = 500 * time.Millisecond
	helperMB        = 48
	ffmpegMB        = 32
	staysBehind     = "stays behind"
)

// playMoombox answers what the tool asks of a Moombox. Its helper comes when it is needed
// and ends some time after that, like the script worker.
func playMoombox(config string) int {
	begin := time.Now()
	custom := os.Getenv(customVariable)
	var settings struct {
		Network    struct{ Port int }
		Downloader struct {
			Resolution int `toml:"max_video_resolution"`
		}
	}
	if _, err := toml.DecodeFile(config, &settings); err != nil || settings.Downloader.Resolution != 360 {
		fmt.Fprintln(os.Stderr, "stand-in: settings", settings, err)
		return 3
	}
	ballast := touched(16 << 20) // makes the first idle time the one with more memory
	here("moombox")
	fmt.Println("a line of the log with", secret)

	var mu sync.Mutex
	status := map[string]string{}
	tokens := map[string]bool{}
	var endHelper func() // nil without a helper
	if custom == alwaysHelped {
		endHelper = startChild("helper", helperMB)
		startChild(staysBehind, 1)
	}

	origin := fmt.Sprintf("http://127.0.0.1:%d", settings.Network.Port)
	answer := func(w http.ResponseWriter, code int, body any) {
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(body)
	}
	http.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		uptime := time.Since(begin)
		if custom == stranger {
			uptime += time.Hour
		}
		answer(w, 200, map[string]any{"uptime": uptime.Seconds()})
	})
	http.HandleFunc("POST /api/jobs", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var body struct{ URL string }
		json.NewDecoder(r.Body).Decode(&body)
		_, id, _ := strings.Cut(body.URL, "https://www.youtube.com/watch?v=")
		if r.Header.Get("Origin") != origin || id != liveID && id != videoID {
			answer(w, 403, secret)
			return
		}
		switch {
		case id == videoID:
			status[id] = "Finished"
		case custom == shortLived:
			os.Exit(7)
		case custom == alwaysHelped:
			status[id] = "Error"
		default:
			status[id] = "Downloading"
			endHelper = startChild("helper", helperMB)
		}
		runtime.KeepAlive(ballast)
		ballast = nil
		debug.FreeOSMemory()
		tokens[id] = true // a download may make the token for its own video
		time.AfterFunc(900*time.Millisecond, startChild("ffmpeg", ffmpegMB))
		answer(w, 201, map[string]string{"id": id})
	})
	http.HandleFunc("GET /api/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		answer(w, 200, map[string]string{"status": status[r.PathValue("id")], "error": secret})
	})
	http.HandleFunc("POST /api/jobs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		tell("cancel " + r.PathValue("id")).Close()
		if status[r.PathValue("id")] != "Downloading" {
			answer(w, 400, secret)
			return
		}
		status[r.PathValue("id")] = "Cancelled"
		time.AfterFunc(500*time.Millisecond, func() {
			mu.Lock()
			defer mu.Unlock()
			endHelper()
			endHelper = nil
		})
		answer(w, 200, nil)
	})
	http.HandleFunc("POST /get_pot", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var body struct {
			Binding string `json:"content_binding"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		if !tokens[body.Binding] && endHelper == nil {
			endHelper = startChild("helper", helperMB)
			time.Sleep(coldTokenTakes)
		}
		tokens[body.Binding] = true
		answer(w, 200, map[string]string{"poToken": secret})
	})
	fmt.Fprintln(os.Stderr, http.ListenAndServe(strings.TrimPrefix(origin, "http://"), nil))
	return 1
}

// startChild starts a process and returns when that has its memory. It ends with end, or
// with this process.
func startChild(role string, megabytes int) (end func()) {
	program, err := os.Executable()
	if err == nil && role == "ffmpeg" { // is known by its name
		ffmpeg := filepath.Join(filepath.Dir(program), "ffmpeg"+filepath.Ext(program))
		if err = os.Link(program, ffmpeg); os.IsExist(err) {
			err = nil
		}
		program = ffmpeg
	}
	cmd := exec.Command(program, "child", role, strconv.Itoa(megabytes))
	in, e := cmd.StdinPipe()
	err = cmp.Or(err, e)
	out, e := cmd.StdoutPipe()
	err = cmp.Or(err, e)
	if err == nil {
		err = cmd.Start()
	}
	if err == nil {
		_, err = out.Read(make([]byte, 1))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "stand-in: starting", role, err)
		os.Exit(8)
	}
	return func() {
		in.Close()
		cmd.Wait()
	}
}

// playChild holds some memory until its input ends.
func playChild(role, megabytes string) int {
	size, _ := strconv.Atoi(megabytes)
	held := touched(size << 20)
	here(role)
	fmt.Println("ready")
	if role == staysBehind {
		time.Sleep(time.Hour)
	}
	io.Copy(io.Discard, os.Stdin)
	runtime.KeepAlive(held)
	return 0
}

// touched returns memory that the process really has.
func touched(size int) []byte {
	b := make([]byte, size)
	for i := 0; i < size; i += 4096 {
		b[i] = 1
	}
	return b
}

// audience is where the stand-ins of a test say that they are there.
type audience struct {
	mu      sync.Mutex
	present []presence // whoever has come
	running int        // how many of them have not ended
}

// newAudience waits for the stand-ins that the tool starts from now on. custom says what
// is odd about them.
func newAudience(t *testing.T, custom string) *audience {
	t.Helper()
	a := new(audience)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	t.Setenv(audienceVariable, listener.Addr().String())
	t.Setenv(customVariable, custom)
	desk(t)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("panic: %v", r)
			}
		}()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return // the test is over
			}
			go func() {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("panic: %v", r)
					}
				}()
				a.attend(conn)
			}()
		}
	}()
	return a
}

// attend stays with one process until it ends.
func (a *audience) attend(conn net.Conn) {
	defer conn.Close()
	lines := bufio.NewReader(conn)
	line, _ := lines.ReadBytes('\n')
	var p presence
	if json.Unmarshal(line, &p) != nil {
		return
	}
	a.mu.Lock()
	a.present = append(a.present, p)
	a.running++
	a.mu.Unlock()
	conn.Write([]byte{'\n'})
	lines.ReadByte() // nothing comes but the end
	a.mu.Lock()
	a.running--
	a.mu.Unlock()
}

// roles counts who has come, by role.
func (a *audience) roles() map[string]int {
	a.mu.Lock()
	defer a.mu.Unlock()
	roles := map[string]int{}
	for _, p := range a.present {
		roles[p.Role]++
	}
	return roles
}

// wantNobody checks that whoever has come has ended.
func (a *audience) wantNobody(t *testing.T) {
	t.Helper()
	running := 0
	for range 100 {
		a.mu.Lock()
		running = a.running
		a.mu.Unlock()
		if running == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("%d processes are still running", running)
}
