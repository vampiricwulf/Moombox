package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"

	"github.com/vampiricwulf/Moombox/internal/utils"
)

// removeNodeLeftovers deletes what the versions up to 2.10.4 have left on the disk. They
// ran YouTube's scripts in a Node.js of their own, which they unpacked into the user's
// cache folder (110 to 150 MB), and they kept YouTube's players in the temporary folder.
//
// Nothing here is worth more than a Debug line: what cannot be deleted today, perhaps
// because it is still open, gets another try at the next start.
//
// It must not run before the player cache has been built, which decides where the players
// are.
func removeNodeLeftovers(userCacheDir string, logger interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}) {
	if userCacheDir == "" { // the paths would begin in the working directory
		return
	}
	moombox := filepath.Join(userCacheDir, "Moombox")
	// Only this one: beside it are the players and, on Windows, the lock of the running
	// Moombox.
	node := filepath.Join(moombox, "sidecar")
	if err := removeUnpackedNode(node); err != nil {
		logger.Debug("could not delete the Node.js that an older version has unpacked", "path", node, "error", err)
	}
	// The player cache creates this folder. Where it cannot, the players are still in the
	// temporary one, and in use.
	if info, err := os.Stat(filepath.Join(moombox, "players", "player_cache")); err != nil || !info.IsDir() {
		return
	}
	if err := removeOldPlayers(os.TempDir()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		logger.Debug("could not delete the YouTube players that an older version has left in the temporary folder", "error", err)
	}
}

// removeUnpackedNode deletes the folder into which an older version has unpacked Node.js.
//
// The stamp goes first, and as long as it is there, nothing else goes. An older version that
// comes back takes the folder for complete when it finds its stamp and two of the files.
// Without the stamp it unpacks everything again.
func removeUnpackedNode(dir string) error {
	if err := utils.RemoveFile(filepath.Join(dir, "version.txt")); err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

// oldPlayerRe matches the names that Moombox has given to a player and to what belongs to
// it. The .tmp names are those of files that were still being written when Moombox was
// killed.
var oldPlayerRe = regexp.MustCompile(`^([0-9a-f]{16}|[0-9a-f]{64})` +
	`\.(js|meta\.json|sigspec\.json|preprocessed\.js|prepared-ejs-[0-9a-f]{7}-r[0-9]+\.js)` +
	`(\.([0-9]+\.)?tmp)?$`)

// removeOldPlayers deletes the players in the temporary folder. The two folders that they
// were in stay: a second Moombox of an older version can still be running with the same
// temporary folder, and it creates them only when it starts. Without them it could keep no
// player.
//
// On Linux the temporary folder belongs to all users, and what lies there under the right
// name can be somebody else's. So only files with the names above go, and nothing is
// deleted through a link that leads out of the temporary folder: the players that are in
// use have the same names.
//
// It ends with the first file that cannot be deleted. The names are in order, so no player
// stays without its record, from which an older version knows how old it is.
func removeOldPlayers(tempDir string) error {
	root, err := os.OpenRoot(tempDir)
	if err != nil {
		return err
	}
	defer root.Close()

	const dir = "yt-cipher/player_cache"
	info, err := root.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() { // a pipe, for example, would block whoever opens it
		return fmt.Errorf("%s is no folder", filepath.Join(tempDir, dir))
	}
	files, err := fs.ReadDir(root.FS(), dir)
	if err != nil {
		return err
	}
	for _, file := range files {
		if file.Type().IsRegular() && oldPlayerRe.MatchString(file.Name()) {
			if err := root.Remove(dir + "/" + file.Name()); err != nil {
				return err
			}
		}
	}
	return nil
}
