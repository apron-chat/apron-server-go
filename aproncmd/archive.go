package aproncmd

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/store"
)

// commandsUsage lists the commands besides serving, which the store
// --store names takes, with no server running on it.
const commandsUsage = `aprond [options] export <file>      write the store's history to an archive (ARCHIVE.md v1; - for stdout, .gz to compress)
aprond [options] import <file>...   add the rooms of archives, such as apron-server-cloudflare's backups, to the store
aprond [options] store copy <store> copy the store, such as sqlite:other.db, to an empty one`

// runCommand runs the command that args name on the store options.Store
// names, and reports whether args named one. Each works on a store that
// no server has open: stop aprond first.
func runCommand(ctx context.Context, args []string, options Options, stdout io.Writer) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	usage := func() error { return fmt.Errorf("usage:\n%s", commandsUsage) }
	switch args[0] {
	case "export", "import":
	case "store":
		if len(args) != 3 || args[1] != "copy" {
			return true, usage()
		}
	default:
		return true, fmt.Errorf("unknown command %q\nusage:\n%s", args[0], commandsUsage)
	}
	if len(args) < 2 || args[0] == "export" && len(args) != 2 {
		return true, usage()
	}
	if args[0] == "import" {
		// Written, so locked: it fails while aprond has the store open.
		st, err := store.Open(options.Store)
		if err != nil {
			return true, err
		}
		defer st.Close()
		for _, path := range args[1:] {
			if err := importArchive(ctx, st, path, stdout); err != nil {
				return true, fmt.Errorf("%s: %w", path, err)
			}
		}
		return true, nil
	}
	// Only read, as it is at one moment: aprond may have it open.
	st, err := store.OpenReader(ctx, options.Store)
	if err != nil {
		return true, err
	}
	defer st.Close()
	if args[0] == "export" {
		return true, exportArchive(ctx, st, args[1], options, stdout)
	}
	return true, copyStore(ctx, st, args[2], stdout)
}

// exportArchive writes the store's history to path, - for stdout,
// compressed with gzip when path ends in .gz.
func exportArchive(ctx context.Context, st store.Reader, path string, options Options, stdout io.Writer) (err error) {
	var w io.Writer = stdout
	var f *os.File
	if path != "-" {
		if f, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err != nil {
			return err
		}
		defer func() {
			if closed := f.Close(); err == nil {
				err = closed
			}
			if err != nil {
				_ = os.Remove(path)
			}
		}()
		w = f
	}
	buffered := bufio.NewWriterSize(w, 1<<20)
	w = buffered
	var zw *gzip.Writer
	if strings.HasSuffix(path, ".gz") {
		zw = gzip.NewWriter(buffered)
		w = zw
	}
	report, err := aprond.ExportArchive(ctx, st, w, aprond.ExportOptions{Server: serverURL(options)})
	if err != nil {
		return err
	}
	if zw != nil {
		if err := zw.Close(); err != nil {
			return err
		}
	}
	if err := buffered.Flush(); err != nil {
		return err
	}
	if f != nil {
		fmt.Fprintf(stdout, "exported %d rooms, %d users, %d records to %s\n", report.Rooms, report.Users, report.Records, path)
		for _, id := range report.Truncated {
			fmt.Fprintf(stdout, "room %s lists only some of its members, as a listing is one line\n", id)
		}
	}
	return nil
}

// serverURL is the WebSocket URL of the server, as an archive's header
// names it, "" when not known.
func serverURL(options Options) string {
	public := strings.TrimSuffix(options.PublicURL, "/")
	switch {
	case strings.HasPrefix(public, "https://"):
		return "wss://" + strings.TrimPrefix(public, "https://") + "/ws"
	case strings.HasPrefix(public, "http://"):
		return "ws://" + strings.TrimPrefix(public, "http://") + "/ws"
	}
	return ""
}

// importArchive adds the archive at path to the store, decompressing it
// when it is gzip's.
func importArchive(ctx context.Context, st store.Store, path string, stdout io.Writer) error {
	open := func() (io.ReadCloser, error) { return openArchive(path) }
	report, err := aprond.ImportArchive(ctx, st, open, aprond.ImportOptions{})
	if err != nil {
		return err
	}
	if report.Resumed {
		fmt.Fprintf(stdout, "%s: finishing the import of it that did not finish\n", path)
	}
	fmt.Fprintf(stdout, "%s: added %d rooms %v, %d records (%d held already, %d moved to free log_ids), %d messages; %d users have accounts here, %d placeholders made (%d renamed)",
		path, len(report.Rooms), report.Rooms, report.Records, report.Duplicates, len(report.Moved), report.Messages, report.Matched, report.Placeholders, len(report.Renamed))
	if len(report.Skipped) > 0 {
		fmt.Fprintf(stdout, "; skipped %d rooms held here already or without history %v", len(report.Skipped), report.Skipped)
	}
	if report.Invalid > 0 {
		fmt.Fprintf(stdout, "; skipped %d lines and records that are not valid", report.Invalid)
	}
	fmt.Fprintln(stdout)
	return nil
}

// openArchive opens the archive at path, - for stdin, which can be read
// only once, decompressing it when it starts as gzip does.
func openArchive(path string) (io.ReadCloser, error) {
	if path == "-" {
		return nil, errors.New("an import reads its archive twice: name a file, not -")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	r := bufio.NewReaderSize(f, 1<<20)
	if magic, _ := r.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		zr, err := gzip.NewReader(r)
		if err != nil {
			f.Close()
			return nil, err
		}
		return readCloser{zr, f}, nil
	}
	return readCloser{r, f}, nil
}

type readCloser struct {
	io.Reader
	io.Closer
}

// copyStore copies the store to the one that name names, which must hold
// nothing.
func copyStore(ctx context.Context, src store.Reader, name string, stdout io.Writer) error {
	if name == "memory" {
		return errors.New("a copy to memory keeps nothing: name a store such as sqlite:other.db")
	}
	dst, err := store.Open(name)
	if err != nil {
		return err
	}
	// Open, so locked, before it is found empty: nothing writes it between.
	defer dst.Close()
	empty := true
	_ = dst.Load(ctx, func(store.Entry) error {
		empty = false
		return io.EOF
	})
	if logged, err := dst.History(ctx, store.HistoryParams{AllRooms: true, Limit: 1, WithoutRaw: true}); err != nil {
		return err
	} else if len(logged.Records) > 0 {
		empty = false
	}
	if !empty {
		return fmt.Errorf("%s holds a store already: copy to an empty one", name)
	}
	if err := store.Copy(ctx, dst, src); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "copied the store to %s\n", name)
	return nil
}
