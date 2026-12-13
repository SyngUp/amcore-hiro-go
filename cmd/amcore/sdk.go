package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/ampapi/library"
	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/download"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

var errUsage = errors.New("invalid arguments")

// Allow options on either side of the one positional argument. Never echo
// flag errors: they can include an account selector or a signed URL.
func parseFlags(fs *flag.FlagSet, args []string, positional bool) (string, error) {
	fs.SetOutput(io.Discard)
	var arg string
	err := fs.Parse(args)
	if err == nil && positional && fs.NArg() > 0 {
		arg = strings.TrimSpace(fs.Arg(0))
		err = fs.Parse(fs.Args()[1:])
	}
	if err == flag.ErrHelp {
		return "", err
	}
	if err != nil || fs.NArg() != 0 || positional && arg == "" {
		return "", errUsage
	}
	return arg, nil
}

type sdkCommand struct {
	name, arg, storefront, quality string
	config                         amsdk.Config
	file                           download.File
	page                           library.ItemsOptions
}

// The ID also becomes the default file name, so it must not contain paths.
var libraryID = regexp.MustCompile(`^i\.[A-Za-z0-9._-]+$`)

func parseSDK(name string, args []string) (sdkCommand, error) {
	c := sdkCommand{name: name}
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.StringVar(&c.config.StateDir, "state", defaultStateDir(), "state directory")
	fs.StringVar(&c.config.Account, "account", "", "account selector")
	switch name {
	case "search":
		fs.Func("storefront", "anonymous catalog storefront", func(value string) error {
			c.storefront = strings.ToLower(value)
			if !ampapi.ValidStorefront(c.storefront) {
				return errUsage
			}
			return nil
		})
	case "library":
		fs.IntVar(&c.page.Limit, "limit", 25, "page size")
		fs.IntVar(&c.page.Offset, "offset", 0, "first result")
	case "download":
		fs.StringVar(&c.quality, "quality", "", "preferred audio quality")
		fs.StringVar(&c.file.Path, "out", "", "output path")
		fs.BoolVar(&c.file.Overwrite, "overwrite", false, "replace an existing file")
	case "replay":
	default:
		return c, errUsage
	}
	arg, err := parseFlags(fs, args, name != "replay")
	if err != nil {
		return c, err
	}
	c.arg = arg
	switch name {
	case "search":
		if c.storefront != "" && c.config.Account != "" {
			return c, errors.New("use --storefront without --account")
		}
	case "library":
		if arg != "songs" || c.page.Limit < 1 || c.page.Limit > 100 || c.page.Offset < 0 {
			return c, errUsage
		}
	case "download":
		if !ampapi.IsCatalogID(arg) && !libraryID.MatchString(arg) {
			return c, amsdk.ErrSongID
		}
		if c.quality != "" && !slices.Contains(playback.Qualities, c.quality) {
			return c, errors.New("expected efficient, high, lossless or hires; use run for a native codec")
		}
		if c.file.Path == "" {
			c.file.Path = arg + ".m4a"
		}
	}
	return c, nil
}

func cmdSDK(ctx context.Context, name string, args []string, out io.Writer) error {
	c, err := parseSDK(name, args)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if c.storefront != "" {
		data := amsdk.NewData(amsdk.DataConfig{Scope: playback.Scope{Storefront: c.storefront}})
		songs, err := data.SearchSongs(ctx, c.arg)
		return sdkError(writeSongs(enc, songs, err))
	}
	client, err := amsdk.Open(c.config)
	if err != nil {
		return sdkError(err)
	}
	s, err := client.Session(ctx)
	if err == nil {
		err = c.execute(ctx, s, enc)
	}
	return sdkError(errors.Join(err, client.Close()))
}

func (c sdkCommand) execute(ctx context.Context, s *amsdk.Session, enc *json.Encoder) error {
	switch c.name {
	case "search":
		songs, err := s.SearchSongs(ctx, c.arg)
		return writeSongs(enc, songs, err)
	case "library":
		songs, err := s.Library().Songs(ctx, c.page)
		return writeSongs(enc, songs, err)
	case "replay":
		r, err := s.Replay(ctx)
		if err != nil {
			return err
		}
		return enc.Encode(struct {
			Year       int      `json:"year"`
			TopSongs   []string `json:"topSongs"`
			TopArtists []string `json:"topArtists"`
			TopAlbums  []string `json:"topAlbums"`
		}{r.Year, replayNames(r.TopSongs, "song"), replayNames(r.TopArtists, "artist"), replayNames(r.TopAlbums, "album")})
	case "download":
		res, err := c.download(ctx, s)
		if err != nil {
			return err
		}
		return enc.Encode(res)
	}
	return errUsage
}

func (c sdkCommand) download(ctx context.Context, s *amsdk.Session) (download.Result, error) {
	song := amsdk.SongFromID(c.arg)
	if c.quality == "" {
		return s.DownloadSong(ctx, song, c.file)
	}
	req, err := song.Request(c.quality, playback.QualityPolicy{})
	if err != nil {
		return download.Result{}, err
	}
	return s.Download(ctx, req, c.file)
}

func writeSongs(enc *json.Encoder, songs []amsdk.Song, err error) error {
	if err != nil {
		return err
	}
	type row struct {
		CatalogID string `json:"catalogId,omitempty"`
		LibraryID string `json:"libraryId,omitempty"`
		Title     string `json:"title"`
		Artist    string `json:"artist"`
	}
	rows := make([]row, 0, len(songs))
	for _, s := range songs {
		rows = append(rows, row{s.CatalogID, s.LibraryID, s.Title, s.ArtistName})
	}
	return enc.Encode(rows)
}

// Summary IDs are not playable IDs. Keep ranks even for missing metadata,
// without serializing the original response, its URLs or pagination links.
func replayNames(view *ampapi.Relationship, kind string) []string {
	if view == nil {
		return nil
	}
	names := make([]string, len(view.Data))
	for i, entry := range view.Data {
		if rel := entry.Related(kind).Data; len(rel) > 0 {
			names[i] = rel[0].Attrs().Name
		}
	}
	return names
}

func sdkError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, amcore.ErrNoAccount), errors.Is(err, amcore.ErrAccountNotFound):
		return errors.New("no matching login; check --state and --account")
	case errors.Is(err, os.ErrExist):
		return errors.New("output exists; pass --overwrite to replace it")
	case errors.Is(err, os.ErrPermission):
		return errors.New("permission denied")
	case errors.Is(err, library.ErrReplayUnavailable):
		return library.ErrReplayUnavailable
	}
	d := playback.Diagnose(err)
	if d.Status != 0 {
		return fmt.Errorf("%s (HTTP %d)", d.Code, d.Status)
	}
	return errors.New(d.Code)
}
