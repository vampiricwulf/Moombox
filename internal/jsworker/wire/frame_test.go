package wire

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/vampiricwulf/Moombox/internal/jsengine"
)

// After an update an older Moombox still hands its compiled players to the worker that is
// there now. One with another engine would believe what it loads, and crash. So each of the
// three parts makes it a worker of another release.
func TestWhatMakesAnotherProtocol(t *testing.T) {
	seen := map[string]string{Protocol: "this release"}
	for what, other := range map[string]string{
		"other messages":      protocol(messages+1, jsengine.Version, PlayerFormat),
		"another engine":      protocol(messages, jsengine.Version+".1", PlayerFormat),
		"another player text": protocol(messages, jsengine.Version, PlayerFormat+1),
	} {
		if same := seen[other]; same != "" {
			t.Errorf("%s and %s have the same protocol, %s", what, same, other)
		}
		seen[other] = what
	}
	if own := protocol(messages, jsengine.Version, PlayerFormat); own != Protocol {
		t.Errorf("the protocol is %q, want %q, which has the present three parts", Protocol, own)
	}
	if strings.ContainsFunc(Protocol, func(r rune) bool { return r <= ' ' || strings.ContainsRune(`"'\$&|<>^%`, r) }) {
		t.Errorf("the protocol is %q, which is no plain word for a command line", Protocol)
	}
}

// Over a real pipe, as between the two processes, because what a write of nothing
// does to the reader of a pipe is up to the system.
func TestMessagesSurviveTheTrip(t *testing.T) {
	sent := []Message{
		{Hello: &Hello{Protocol: "1", Version: "2.10.4"}},
		{ID: 1, Op: OpBotGuard, Body: json.RawMessage("{\n\"Page\": 1,\r\n\"Program\": \"a\\nb<\" }"), Files: [][]byte{[]byte("two\nlines\x00\xff"), {}}},
		{ID: 1 << 60, Body: json.RawMessage(`"ü\u2028"`), Files: [][]byte{{}}, Sizes: []int{99, 99}}, // Write knows better
		{ID: 2, Err: NewError(KindTime, "opening the page did not finish")},
		{ID: 3, Files: [][]byte{bytes.Repeat([]byte("\n{}"), 1<<20)}},
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	written := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("panic: %v", r)
			}
		}()
		defer w.Close()
		for _, m := range sent {
			if err := Write(w, m); err != nil {
				written <- err
				return
			}
		}
		written <- nil
	}()
	in := bufio.NewReader(r)
	for i, want := range sent {
		got, err := Read(in)
		if err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
		if !sameJSON(got.Body, want.Body) {
			t.Errorf("message %d has the body %s, want %s", i, got.Body, want.Body)
		}
		want.Sizes = nil
		for _, file := range want.Files {
			want.Sizes = append(want.Sizes, len(file))
		}
		got.Body, want.Body = nil, nil
		if !reflect.DeepEqual(got, want) {
			t.Errorf("message %d arrived as %.200v, want %.200v", i, got, want)
		}
	}
	if _, err := Read(in); err != io.EOF {
		t.Errorf("after the last message Read gives %v, want io.EOF", err)
	}
	if err := <-written; err != nil {
		t.Errorf("writing: %v", err)
	}
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	return len(a) == 0 && len(b) == 0 ||
		json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// A message at a limit gets there. One that is over it leaves the pipe as it was, so
// that another can take its place.
func TestTheLimits(t *testing.T) {
	const around = len(`{"Body":""}` + "\n")
	body := func(text string) Message { return Message{Body: json.RawMessage(`"` + text + `"`)} }
	for _, c := range []struct {
		name string
		m    Message
		want error
	}{
		{"the longest line", body(strings.Repeat("x", MaxLine-around)), nil},
		{"a line that is one byte longer", body(strings.Repeat("x", MaxLine-around+1)), ErrTooLarge},
		{"a line that JSON makes longer", body(strings.Repeat("<", MaxLine/2)), ErrTooLarge},
		{"the largest attachment", Message{Files: [][]byte{nil, make([]byte, MaxFile)}}, nil},
		{"an attachment that is one byte larger", Message{Files: [][]byte{nil, make([]byte, MaxFile+1)}}, ErrTooLarge},
		{"three attachments", Message{Files: make([][]byte, 3)}, ErrTooLarge},
	} {
		var pipe bytes.Buffer
		if err := Write(&pipe, c.m); err != c.want {
			t.Errorf("%s: Write gives %v, want %v", c.name, err, c.want)
		}
		if c.want != nil {
			if pipe.Len() != 0 {
				t.Errorf("%s: Write refused it after %d bytes, want none", c.name, pipe.Len())
			}
			continue
		}
		got, err := Read(bufio.NewReader(&pipe))
		if err != nil || !bytes.Equal(got.Body, c.m.Body) || len(got.Files) != len(c.m.Files) || pipe.Len() != 0 {
			t.Errorf("%s: Read gives %v and leaves %d bytes, want all of it", c.name, err, pipe.Len())
		}
	}
}

// zeros is an input of the digit 0 that never ends.
type zeros struct{ read int }

func (z *zeros) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = '0'
	}
	z.read += len(p)
	return len(p), nil
}

// Whoever is on the other side can say what it likes. Nothing is read or allocated for
// a message that is over the limits.
func TestWhatIsTooLargeIsNotRead(t *testing.T) {
	const buffer = 4096
	for _, c := range []struct {
		start        string // the zeros come after it
		read, memory int    // at most; memory is all that was allocated on the way
	}{
		{`{"Body":1`, MaxLine, 8 * MaxLine}, // the line is copied each time that it grows
		{`{"Sizes":[33554433]}` + "\n", 0, MaxLine},
		{`{"Sizes":[5,33554433]}` + "\n", 0, MaxLine},
		{`{"Sizes":[9223372036854775807]}` + "\n", 0, MaxLine},
		{`{"Sizes":[18446744073709551616]}` + "\n", 0, MaxLine},
		{`{"Sizes":[-1]}` + "\n", 0, MaxLine},
		{`{"Sizes":[5,5,5]}` + "\n", 0, MaxLine},
	} {
		rest := new(zeros)
		in := bufio.NewReaderSize(io.MultiReader(strings.NewReader(c.start), rest), buffer)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		_, err := Read(in)
		runtime.ReadMemStats(&after)
		if err == nil {
			t.Errorf("%q and zeros: Read takes it for a message", c.start)
		}
		if rest.read > c.read+buffer {
			t.Errorf("%q and zeros: Read took %d of them, want %d at most", c.start, rest.read, c.read+buffer)
		}
		if memory := after.TotalAlloc - before.TotalAlloc; memory > uint64(c.memory) {
			t.Errorf("%q and zeros: Read allocated %d bytes, want %d at most", c.start, memory, c.memory)
		}
	}
}

// Between two messages the other side has finished. Within one it has not.
func TestTheEndOfTheInput(t *testing.T) {
	var pipe bytes.Buffer
	if err := Write(&pipe, Message{ID: 7, Files: [][]byte{[]byte("ab"), []byte("cd")}}); err != nil {
		t.Fatal(err)
	}
	whole := pipe.String()
	for end := range len(whole) + 1 {
		want := io.ErrUnexpectedEOF
		switch end {
		case 0:
			want = io.EOF
		case len(whole):
			want = nil
		}
		if _, err := Read(bufio.NewReader(strings.NewReader(whole[:end]))); err != want {
			t.Errorf("%q gives %v, want %v", whole[:end], err, want)
		}
	}
}

// The error goes into the log, which must not hold what a request can hold.
func TestALineThatIsNoMessage(t *testing.T) {
	const secret = "7315973159"
	for _, line := range []string{
		"",
		secret,
		"[" + secret + "]",
		`{"ID":"` + secret + `"}`,
		`{"ID":` + strings.Repeat(secret, 3) + `}`,
		`{"Body":{"` + secret + `":x}}`,
		`{"Body":"` + secret,
		`{"ID":1} ` + secret,
	} {
		_, err := Read(bufio.NewReader(strings.NewReader(line + "\n")))
		if err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("%q gives %v, want an error that is no end of the input", line, err)
		} else if strings.Contains(err.Error(), secret) {
			t.Errorf("%q gives an error that holds a part of it: %v", line, err)
		}
	}
}
