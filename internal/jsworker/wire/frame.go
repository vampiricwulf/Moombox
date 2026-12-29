package wire

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/vampiricwulf/Moombox/internal/jsengine"
)

// Moombox starts the program that it is itself, with Arg and Protocol as the only
// arguments. The file can be of another release by then: an update replaces it some
// time before Moombox restarts.
const (
	// Arg looks like a flag because every release refuses a flag that it does not
	// know. There are some that ignore an unknown word, and would run as a second
	// Moombox on the same database.
	Arg = "-js-worker"

	// messages numbers what the two sides say to each other, which is all that is in
	// this package. When that changes, this has to be raised by hand.
	messages = 1

	// ExitOtherRelease is the exit code of a worker that was asked for another
	// Protocol than its own, or for none. All that it says before is Hello.
	ExitOtherRelease = 9
)

// Protocol says which worker can work for this Moombox: one that knows the messages, and
// that can load the compiled players which Moombox keeps on disk. An engine believes what
// it loads, so it has to be the same one. A new engine and a new PlayerFormat change the
// protocol by themselves.
var Protocol = protocol(messages, jsengine.Version, PlayerFormat)

// protocol makes one word of the three, because it is an argument on a command line.
func protocol(messages int, engine string, format int) string {
	return strings.ReplaceAll(fmt.Sprintf("%d %s %d", messages, engine, format), " ", "-")
}

// How large a message can be. Whoever sends or gets a larger one refuses it.
const (
	MaxLine = 1 << 20  // the line, with its end
	MaxFile = 32 << 20 // each attachment

	maxFiles = 2 // see OpBotGuard
)

// ErrTooLarge is how Write and Read refuse a message that is over the limits.
var ErrTooLarge = errors.New("the message is too large")

// Hello is the first message of a worker. It comes without being asked for.
type Hello struct {
	Protocol string
	Version  string // the release, for the log
}

// Message is what the two sides send each other. It is one line of JSON, and after
// that come the attachments, byte for byte.
//
// To each request the worker sends one answer, which has the number of the request.
// Answers come in any order. One without an Err has what the request asked for.
type Message struct {
	ID    int64           `json:",omitempty"` // the number of the request
	Op    string          `json:",omitempty"` // only in a request
	Body  json.RawMessage `json:",omitempty"`
	Err   *Error          `json:",omitempty"` // only in an answer
	Hello *Hello          `json:",omitempty"`

	Sizes []int    `json:",omitempty"` // of the attachments; Write puts them there
	Files [][]byte `json:"-"`          // the attachments
}

// Write sends a message. If it returns ErrTooLarge, nothing was sent, and another
// message can be. Only one goroutine at a time may send.
func Write(w io.Writer, m Message) error {
	m.Sizes = nil
	for _, file := range m.Files {
		m.Sizes = append(m.Sizes, len(file))
	}
	if err := checkSizes(m.Sizes); err != nil {
		return err
	}
	line, err := json.Marshal(m)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	if len(line) > MaxLine {
		return ErrTooLarge
	}
	if _, err := w.Write(line); err != nil {
		return err
	}
	for _, file := range m.Files {
		if _, err := w.Write(file); err != nil {
			return err
		}
	}
	return nil
}

// Read returns the next message. The end of the input is io.EOF if it comes between
// two messages, and io.ErrUnexpectedEOF within one. After an error nobody can tell
// where the next message begins, so there is no reading on.
func Read(r *bufio.Reader) (Message, error) {
	line, err := readLine(r)
	if err != nil {
		return Message{}, err
	}
	var m Message
	if json.Unmarshal(line, &m) != nil {
		return Message{}, errNoMessage // what json says can hold a part of the line
	}
	if err := checkSizes(m.Sizes); err != nil {
		return Message{}, err
	}
	for _, size := range m.Sizes {
		file := make([]byte, size)
		if _, err := io.ReadFull(r, file); err != nil {
			return Message{}, unexpected(err)
		}
		m.Files = append(m.Files, file)
	}
	return m, nil
}

var errNoMessage = errors.New("a line is no message")

// readLine returns the next line. It gives up as soon as the line is too long.
func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		part, err := r.ReadSlice('\n')
		if len(line)+len(part) > MaxLine {
			return nil, ErrTooLarge
		}
		line = append(line, part...)
		switch {
		case err == nil:
			return line, nil
		case err == bufio.ErrBufferFull:
		case len(line) > 0:
			return nil, unexpected(err)
		default:
			return nil, err
		}
	}
}

func unexpected(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

func checkSizes(sizes []int) error {
	if len(sizes) > maxFiles {
		return ErrTooLarge
	}
	for _, size := range sizes {
		switch {
		case size < 0:
			return errNoMessage
		case size > MaxFile:
			return ErrTooLarge
		}
	}
	return nil
}
