package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cplieger/go/core/envx"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/ownersock"
	"github.com/cplieger/plex-language-sync/internal/deepscan"
	"github.com/cplieger/plex-language-sync/internal/store"
	"github.com/cplieger/plex-language-sync/internal/streams"
)

// Only the running app may open its store and scan, so the commands "changes" and
// "scan" ask it through a socket that nobody but the container's user reaches.

func adminSocket() string {
	return cmp.Or(envx.String(envx.K("ADMIN_SOCKET")), "/run/plex-language-sync/admin.sock")
}

const adminFix = "mount a tmpfs at /run/plex-language-sync for the container's user, as the example compose.yaml does"

const (
	changesPath = "/changes"
	scanPath    = "/scan"
)

// serveAdmin answers the two commands until ctx ends. The app goes on without the
// socket. scans is empty until Plex has answered.
func serveAdmin(ctx context.Context, changes func(context.Context, time.Time) ([]store.Change, error), scans *atomic.Pointer[deepscan.Scheduler]) {
	ln, err := ownersock.Listen(ownersock.Config{Path: adminSocket()})
	if err != nil {
		slog.Warn("admin.socket.unusable", "error", err, "effect", "the commands changes and scan do not work until the next start", "fix", adminFix)
		return
	}
	srv := httpserver.New(httpserver.Chain(adminHandler(ctx, changes, scans), httpserver.Recoverer()))
	srv.ConnContext = ownersock.ConnContext
	if err := httpserver.Run(ctx, srv, ln); err != nil {
		slog.Warn("admin.socket.unusable", "error", err, "effect", "the commands changes and scan do not work until the next start", "fix", adminFix)
	}
}

func adminHandler(app context.Context, changes func(context.Context, time.Time) ([]store.Change, error), scans *atomic.Pointer[deepscan.Scheduler]) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+changesPath, func(w http.ResponseWriter, r *http.Request) {
		since, err := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		if err != nil {
			http.Error(w, "since is no number", http.StatusBadRequest)
			return
		}
		all, err := changes(r.Context(), time.UnixMilli(since))
		if err != nil {
			http.Error(w, "the app cannot read its store, and its log says why", http.StatusInternalServerError)
			return
		}
		answer(w, all)
	})
	mux.HandleFunc("POST "+scanPath, func(w http.ResponseWriter, _ *http.Request) {
		scan := scans.Load()
		if scan == nil {
			http.Error(w, "Plex has not answered since the app started, so there is nothing to scan yet", http.StatusServiceUnavailable)
			return
		}
		// The app's context: whoever asked may stop waiting, and the scan goes on.
		answer(w, scan.Now(app))
	})
	return mux
}

func answer(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// runAdminCommand is "changes" and "scan". It returns the exit code: 0 done, 1 not
// done, 2 for arguments it does not know.
func runAdminCommand(name string, args []string, out, errOut io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(errOut)
	days := 7
	if name == "changes" {
		flags.IntVar(&days, "days", days, fmt.Sprintf("how many days to look back, at most %d", store.ChangeDays))
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() > 0 || days < 1 || days > store.ChangeDays {
		flags.Usage()
		return 2
	}
	var err error
	if name == "scan" {
		err = askScan(ctx, out)
	} else {
		err = askChanges(ctx, out, days)
	}
	if err != nil {
		_, _ = fmt.Fprintln(errOut, err)
		return 1
	}
	return 0
}

// errNoSocket covers a folder that is not there, one of another user and an app that
// is not running: the command cannot tell them apart.
var errNoSocket = errors.New("the app cannot be asked. Its log says admin.socket.unusable when it has no socket. Then " + adminFix + ". Otherwise wait until the container has started")

var errScanIncomplete = errors.New("the scan ended before it had seen everything, and the app's log says why. The next one goes over the same time again")

func askScan(ctx context.Context, out io.Writer) error {
	_, _ = fmt.Fprintln(out, "Scanning. Ctrl-C stops the waiting, not the scan.")
	var complete bool
	if err := ask(ctx, http.MethodPost, scanPath, &complete); err != nil {
		return err
	}
	if !complete {
		return errScanIncomplete
	}
	_, _ = fmt.Fprintln(out, "Done.")
	return nil
}

func askChanges(ctx context.Context, out io.Writer, days int) error {
	var all []store.Change
	since := url.Values{"since": {strconv.FormatInt(time.Now().AddDate(0, 0, -days).UnixMilli(), 10)}}
	if err := ask(ctx, http.MethodGet, changesPath+"?"+since.Encode(), &all); err != nil {
		return err
	}
	if len(all) == 0 {
		_, _ = fmt.Fprintf(out, "The app has changed nothing in the last %d days.\n", days)
		return nil
	}
	if len(all) == store.MaxChanges {
		_, _ = fmt.Fprintf(out, "Only the newest %d changes are listed.\n", len(all))
	}
	for _, d := range decisions(all) {
		_, _ = fmt.Fprintln(out, d.line())
	}
	return nil
}

func ask(ctx context.Context, method, path string, into any) error {
	req, err := http.NewRequestWithContext(ctx, method, "http://admin"+path, http.NoBody)
	if err != nil {
		return err
	}
	resp, err := ownersock.Client(adminSocket()).Do(req)
	if refused, ok := errors.AsType[*ownersock.Error](err); ok {
		if refused.Code == ownersock.CodeDenied || refused.Code == ownersock.CodeUnavailable {
			return errNoSocket
		}
		return errors.New(refused.Hint)
	}
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		return errors.New(string(text))
	}
	return json.NewDecoder(resp.Body).Decode(into)
}

// decision is what one choice changed: the same on several episodes of a show.
type decision struct {
	first, last *store.Change
	episodes    int
}

// decisions puts the changes of one choice together, the oldest first. Those of
// several people and shows can lie between each other, since the app works through
// new episodes one by one and for everybody.
func decisions(all []store.Change) []*decision {
	var list []*decision
	open := map[store.Change]*decision{}
	for i := range all {
		c := &all[i]
		key := *c
		key.At, key.Season, key.Episode = time.Time{}, 0, 0
		d := open[key]
		again := d != nil && d.last.Season == c.Season && d.last.Episode == c.Episode
		if d == nil || again || c.At.Sub(d.last.At) > time.Minute {
			d = &decision{first: c}
			open[key] = d
			list = append(list, d)
		}
		d.last = c
		d.episodes++
	}
	return list
}

func (d *decision) line() string {
	c := d.first
	line := fmt.Sprintf("%s  %s  '%s' S%02dE%02d", c.At.Local().Format("2006-01-02 15:04 MST"), c.Name, c.Show, c.Season, c.Episode)
	if d.episodes > 1 {
		line += fmt.Sprintf(" and %d more", d.episodes-1)
	}
	if c.AudioFrom != c.AudioTo {
		line += fmt.Sprintf("  audio: from %s to %s", c.AudioFrom, c.AudioTo)
	}
	if c.SubtitleFrom != c.SubtitleTo {
		line += fmt.Sprintf("  subtitles: from %s to %s", c.SubtitleFrom, c.SubtitleTo)
	}
	switch c.Source {
	case streams.SourceHousehold:
		return line + "  because " + c.FromName + " watches the show this way"
	case streams.SourceProfile:
		return line + "  because of their language preferences"
	default:
		return line + "  because they picked it"
	}
}
