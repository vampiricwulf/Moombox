package cipher

import (
	"errors"
	"fmt"
	"strings"
)

// checkEjsPin checks that the port of ejs (extractor.go) is in line with the ejs that
// Moombox ships, or that somebody has said why it is not. The error says what to do.
//
// vendored is the file VERSION of the ejs that is shipped, mirrored is ejsPortVersion,
// and note is internal/cipher/ejs_ahead.txt, "" if there is no such file.
//
// When YouTube has a new kind of player, upstream repairs ejs, and that repair can ship
// before the port has followed: what the port cannot solve, ejs solves. Whoever vendors
// a newer ejs before the port follows
//
//   - replaces its files and its VERSION, and builds it,
//   - writes ejs_ahead.txt: on the first line what is in VERSION, and below that why the
//     port does not follow yet,
//   - and leaves the recorded answers in ejs_vectors.json as they are. TestEjsPortVectors
//     goes on checking the port against the ejs that it mirrors, so upstream's new answers
//     come in with the port.
//
// When the port has followed, ejsPortVersion moves, and the note goes.
func checkEjsPin(vendored, mirrored, note string) error {
	vendored = strings.TrimSpace(vendored)
	noted := strings.TrimSpace(note) != ""
	first, reason, _ := strings.Cut(note, "\n")
	switch {
	case vendored == "":
		return errors.New("the VERSION of the vendored ejs is empty: write the commit there that its files are from")
	case vendored == mirrored && noted:
		return errors.New("the port mirrors the vendored ejs again: delete internal/cipher/ejs_ahead.txt")
	case vendored == mirrored:
		return nil
	case !noted:
		return fmt.Errorf("the vendored ejs is %s, and the port mirrors %s: bring internal/cipher/extractor.go in line, check it with TestEjsPortVectors (internal/jsworker), and move ejsPortVersion. "+
			"If that has to wait, write internal/cipher/ejs_ahead.txt: the vendored commit on the first line, and below it why", vendored, mirrored)
	case strings.TrimSpace(first) != vendored:
		return fmt.Errorf("internal/cipher/ejs_ahead.txt is about %q, and the vendored ejs is %s: that has to be the first line", strings.TrimSpace(first), vendored)
	case strings.TrimSpace(reason) == "":
		return errors.New("internal/cipher/ejs_ahead.txt does not say why the port does not follow yet: write that below the first line")
	}
	return nil
}
