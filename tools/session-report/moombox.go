package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// moombox is a Moombox that runs.
type moombox struct {
	address string
	begin   time.Time
	ctx     context.Context // ends with the program; its cause says why
	end     context.CancelCauseFunc
	ended   chan struct{} // closed when the process has ended
	family  *family
	watcher *watcher
}

// settings keep the program to what a session is about: no chat, no browser for cookies
// and no question for a new release. The PC may go to sleep as it likes.
const settings = `[network]
port = %d

[logs]
log_level = "DEBUG"

[downloader]
max_video_resolution = 360
download_chat = false
keep_awake = false

[cookies]
auto_enabled = false
acquisition = "profile"

[updates]
auto_check_updates = false
`

// membersOf is what a watcher sees. The tests let it see less.
var membersOf = (*family).members

// start starts the program. The caller has to stop it.
func start(ctx context.Context, s *stage) (*moombox, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	config := filepath.Join(s.folder, "config.toml")
	if err := os.WriteFile(config, fmt.Appendf(nil, settings, port), 0o600); err != nil {
		return nil, err
	}

	m := &moombox{address: fmt.Sprintf("http://127.0.0.1:%d", port), begin: time.Now(), ended: make(chan struct{})}
	m.ctx, m.end = context.WithCancelCause(ctx)
	cmd := s.command(m.ctx, "-config", config, "-no-tui")
	cmd.Stdout = s.log
	started := make(chan error, 1)
	go func() { // one goroutine from the start to the end, as childproc wants it
		defer func() {
			if r := recover(); r != nil {
				err := fmt.Errorf("panic: %v", r)
				m.end(err)
				select {
				case started <- err:
				default:
				}
			}
			close(m.ended)
		}()
		if err := cmd.Start(); err != nil {
			started <- err
			return
		}
		started <- nil
		cmd.Wait()
		m.end(fmt.Errorf("the program has ended by itself (%v)", cmd.ProcessState))
	}()
	if err := <-started; err != nil {
		m.end(err)
		return nil, err
	}
	m.family, err = newFamily(cmd.Process)
	if err != nil {
		m.end(err)
		<-m.ended
		return nil, err
	}
	m.watcher = watch(cmd.Process.Pid, func() ([]member, error) { return membersOf(m.family) })
	return m, nil
}

// stop ends the program and returns what is wrong with its end. Whatever it has started
// has to end with it. The watcher must have stopped.
func (m *moombox) stop() (wrong []string) {
	m.end(errors.New("the session is over"))
	<-m.ended
	defer m.family.close()
	left := m.family.outlast(lengths.others)
	if left == "" {
		return nil
	}
	wrong = append(wrong, "still running after the program had ended: "+left)
	err := m.family.end()
	if left := m.family.outlast(lengths.others); left != "" {
		wrong = append(wrong, fmt.Sprintf("could not be ended: %s (%v)", left, err))
	}
	return wrong
}

// outlast returns the names of those who are still running after some time.
func (f *family) outlast(d time.Duration) string {
	for end := time.Now().Add(d); ; time.Sleep(50 * time.Millisecond) {
		members, err := f.members()
		if len(members) == 0 && err == nil {
			return ""
		}
		if time.Now().After(end) {
			var names []string
			for _, m := range members {
				names = append(names, m.name)
			}
			if err != nil {
				names = append(names, err.Error())
			}
			return strings.Join(names, ", ")
		}
	}
}

// wait waits, unless the program ends or somebody interrupts.
func (m *moombox) wait(d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-m.ctx.Done():
		return context.Cause(m.ctx)
	}
}

// ready waits until the program answers.
func (m *moombox) ready() error {
	for {
		var status struct{ Uptime float64 }
		err := m.ask("GET", "/api/status", nil, &status)
		since := time.Since(m.begin)
		if err == nil && status.Uptime > since.Seconds() {
			return errors.New("another program is at the port that was free")
		}
		if err == nil || since > time.Minute {
			return err
		}
		if err := m.wait(100 * time.Millisecond); err != nil {
			return err
		}
	}
}

// ask sends a request to the program and decodes the answer into answer, if that is not
// nil. What the program says about an error is not in ours, because it can quote an
// address.
func (m *moombox) ask(method, path string, body, answer any) error {
	ctx, cancel := context.WithTimeout(m.ctx, 100*time.Second)
	defer cancel()
	var text []byte
	if body != nil {
		var err error
		if text, err = json.Marshal(body); err != nil {
			return err
		}
	}
	request, err := http.NewRequestWithContext(ctx, method, m.address+path, bytes.NewReader(text))
	if err != nil {
		return err
	}
	request.Header.Set("Origin", m.address) // it refuses what could come from a website
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		return fmt.Errorf("%s %s: HTTP status %d", method, path, response.StatusCode)
	}
	if answer == nil {
		return nil
	}
	return json.NewDecoder(response.Body).Decode(answer)
}

// job is what the program calls a download.
type job struct{ ID, Status string }

// download has the program download a video. It is an error if the job does not have the
// wanted status some time after that.
func (m *moombox) download(j *job, video string, d time.Duration, want string) error {
	if err := m.ask("POST", "/api/jobs", map[string]string{"url": "https://www.youtube.com/watch?v=" + video}, j); err != nil {
		return err
	}
	if err := m.wait(d); err != nil {
		return err
	}
	if err := m.ask("GET", "/api/jobs/"+url.PathEscape(j.ID), nil, j); err != nil {
		return err
	}
	if j.Status != want {
		return fmt.Errorf("the status is %s, not %s", j.Status, want)
	}
	return nil
}

// token has the program make a token and returns how long that took.
func (m *moombox) token(binding string) (took time.Duration, err error) {
	var answer struct{ PoToken string }
	begin := time.Now()
	err = m.ask("POST", "/get_pot", map[string]string{"content_binding": binding}, &answer)
	if err == nil && answer.PoToken == "" {
		err = errors.New("the answer has no token")
	}
	return time.Since(begin), err
}
