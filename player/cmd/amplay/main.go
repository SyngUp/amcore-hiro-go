// Command amplay plays songs and playlists using the managed SDK player.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/eac3"
	"github.com/SyngUp/amcore-hiro-go/playback"
	"github.com/SyngUp/amcore-hiro-go/player"
	"github.com/SyngUp/amcore-hiro-go/player/audio"
	"github.com/SyngUp/amcore-hiro-go/player/spatial"
)

const usage = `amplay — Apple Music audio

  amplay devices
  amplay heads
  amplay inspect <local.m4a> [--positions]
  amplay render <local.m4a> --out <new.wav> [--layout binaural|5.1|7.1|5.1.2|7.1.4] [--head <id>] [--room dry|near|mid|far] [--dynamics]
  amplay play --file <local.m4a> [--spatial <layout>] [--head <id>] [--room <mode>] [--dynamics] [--device <id>] [--volume <0..1>] [--duration <time>]
  amplay play <song-id> [options]
  amplay play --playlist <id> [options]

  --state <dir>       Account state (default ~/.amcore)
  --account <id>      Account ID, email or region (default active login)
  --quality <level>   Quality (e.g. high, lossless, hires, ec3, hires+ec3)
  --spatial <layout>  Local EC-3 rendering (binaural, 5.1, 7.1, 5.1.2 or 7.1.4)
  --head <id>         SADIE II head model for binaural (D2, D1, H3..H20; see amplay heads)
  --room <mode>       Binaural room externalization (dry, near, mid, far)
  --dynamics          Enable binaural loudness makeup and -1 dBTP true-peak limiter
  --device <id>       Audio output from devices (default system output)
  --volume <0..1>     Volume (default 1; 0 mutes)
  --duration <time>   Stop after playback time, e.g. 3s (default entire queue)

Songs: catalog or i.*. Playlists: catalog pl.* or library p.*; videos are skipped.
Use amcore slots for registered account devices.`

var (
	errUsage    = errors.New("invalid arguments")
	errNoSongs  = errors.New("playlist contains no audio tracks")
	errStalled  = errors.New("playback stopped advancing")
	librarySong = regexp.MustCompile(`^i\.[A-Za-z0-9._-]+$`)
	playlistID  = regexp.MustCompile(`^pl?\.[A-Za-z0-9._-]+$`)
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stdout)
	stop()
	switch {
	case err == nil:
	case errors.Is(err, flag.ErrHelp):
		fmt.Println(usage)
	case errors.Is(err, errUsage):
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	default:
		fmt.Fprintln(os.Stderr, "error:", diagnostic(err))
		os.Exit(1)
	}
}

// Never print a raw playback error: it may contain a stream URL or headers.
func diagnostic(err error) string {
	switch {
	case errors.Is(err, amcore.ErrNoAccount), errors.Is(err, amcore.ErrAccountNotFound):
		return "no matching login; check --state and --account"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return playback.Diagnose(err).Code
	case errors.Is(err, audio.ErrDevice):
		return "audio output unavailable"
	case errors.Is(err, spatial.ErrNoJOC), errors.Is(err, eac3.ErrNoDolbyTrack):
		return "no EC-3 JOC track found"
	case errors.Is(err, spatial.ErrInvalid):
		return "invalid spatial metadata"
	case errors.Is(err, spatial.ErrUnsupported):
		return "unsupported spatial profile or output layout"
	case errors.Is(err, spatial.ErrWAVTooLarge):
		return spatial.ErrWAVTooLarge.Error()
	case errors.Is(err, os.ErrExist):
		return "output file already exists"
	case errors.Is(err, os.ErrNotExist):
		return "file or directory not found"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "incomplete input"
	case errors.Is(err, errNoSongs):
		return errNoSongs.Error()
	case errors.Is(err, errStalled):
		return errStalled.Error()
	case errors.Is(err, amsdk.ErrClosed), errors.Is(err, amsdk.ErrStaleAccount):
		return "session closed"
	}
	d := playback.Diagnose(err)
	if d.Status != 0 {
		return fmt.Sprintf("%s (HTTP %d)", d.Code, d.Status)
	}
	return d.Code
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errUsage
	}
	switch args[0] {
	case "-h", "--help", "help":
		return flag.ErrHelp
	case "devices":
		if len(args) == 2 && (args[1] == "--help" || args[1] == "-h") {
			return flag.ErrHelp
		}
		if len(args) != 1 {
			return errUsage
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		devices, err := player.OutputDevices(ctx)
		if err != nil {
			return errors.Join(audio.ErrDevice, err)
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(devices)
	case "heads":
		if len(args) == 2 && (args[1] == "--help" || args[1] == "-h") {
			return flag.ErrHelp
		}
		if len(args) != 1 {
			return errUsage
		}
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(spatial.HeadModels())
	case "inspect", "render":
		return localSpatial(ctx, args[0], args[1:], out)
	case "play":
		opts, err := parsePlay(args[1:])
		if err != nil {
			return err
		}
		return opts.play(ctx, out)
	}
	return errUsage
}

type options struct {
	config                          amsdk.Config
	song, playlist, device, quality string
	file, layout                    string
	head, room                      string
	dynamics                        bool
	binaural                        spatial.BinauralOptions
	volume                          float64
	duration                        time.Duration
}

func parsePlay(args []string) (options, error) {
	var o options
	dir := "state"
	if home, err := os.UserHomeDir(); err == nil {
		dir = filepath.Join(home, ".amcore")
	}
	fs := flag.NewFlagSet("play", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.config.StateDir, "state", dir, "state directory")
	fs.StringVar(&o.config.Account, "account", "", "account selector")
	fs.StringVar(&o.file, "file", "", "play a local file without an account")
	fs.StringVar(&o.playlist, "playlist", "", "playlist ID")
	fs.StringVar(&o.quality, "quality", "", "preferred audio quality")
	fs.StringVar(&o.layout, "spatial", "", "local EC-3 JOC render layout")
	fs.StringVar(&o.head, "head", "", "SADIE II binaural head model")
	fs.StringVar(&o.room, "room", "", "binaural room externalization")
	fs.BoolVar(&o.dynamics, "dynamics", false, "binaural loudness makeup and true-peak limiter")
	fs.StringVar(&o.device, "device", "", "output ID")
	fs.Float64Var(&o.volume, "volume", 1, "volume")
	fs.DurationVar(&o.duration, "duration", 0, "playback time")
	// Accept options before or after the song, never ignore trailing flags.
	err := fs.Parse(args)
	if err == nil && fs.NArg() > 0 {
		o.song = strings.TrimSpace(fs.Arg(0))
		err = fs.Parse(fs.Args()[1:])
	}
	if err == flag.ErrHelp {
		return o, err
	}
	if err != nil || fs.NArg() != 0 || math.IsNaN(o.volume) || o.volume < 0 || o.volume > 1 {
		return o, errUsage
	}
	var hasBinauralFlag bool
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "file":
			if o.file == "" || o.song != "" {
				err = errUsage
			}
		case "playlist", "quality", "account", "state":
			if o.file != "" || f.Name == "playlist" && o.playlist == "" {
				err = errUsage
			}
		case "head", "room", "dynamics":
			hasBinauralFlag = true
		case "duration":
			if o.duration <= 0 {
				err = errUsage
			}
		}
	})
	if err != nil {
		return o, err
	}
	if o.layout != "" && spatial.Layout(o.layout).Channels() == 0 {
		return o, errUsage
	}
	if hasBinauralFlag {
		if spatial.Layout(o.layout) != spatial.Binaural {
			return o, errUsage
		}
		binaural, verr := spatial.BinauralOptions{
			Head:     o.head,
			Room:     spatial.BinauralRoom(o.room),
			Dynamics: o.dynamics,
		}.Validate()
		if verr != nil {
			return o, errUsage
		}
		o.binaural = binaural
	}
	if o.file != "" {
		return o, nil
	}
	if o.layout != "" {
		if o.quality == "" {
			o.quality = playback.AtmosEC3
		}
		if _, mode := playback.SplitAsk(o.quality); mode != playback.AtmosEC3 {
			return o, errUsage
		}
	}
	if o.playlist != "" {
		if o.song != "" || !playlistID.MatchString(o.playlist) {
			return o, errUsage
		}
	} else if !ampapi.IsCatalogID(o.song) && !librarySong.MatchString(o.song) {
		return o, errUsage
	}
	return o, nil
}

func (o options) play(ctx context.Context, out io.Writer) (err error) {
	if o.file != "" {
		return o.playFile(ctx, out)
	}
	client, err := amsdk.Open(o.config)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, client.Close()) }()
	start, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	s, err := client.Session(start)
	if err != nil {
		return err
	}
	songs, err := o.songs(start, s)
	if err != nil {
		return err
	}
	var playerOpts []player.Option
	if o.layout != "" {
		playerOpts = append(playerOpts, player.WithSpatial(spatial.Layout(o.layout)))
	}
	if o.binaural.Head != "" || o.binaural.Room != "" || o.binaural.Dynamics {
		playerOpts = append(playerOpts, player.WithEngineOptions(player.WithBinauralOptions(o.binaural)))
	}
	if o.quality != "" {
		playerOpts = append(playerOpts, player.WithQuality(o.quality, playback.QualityPolicy{}))
	}
	p, err := player.New(s, playerOpts...)
	if err != nil {
		return err
	}
	defer p.Close()
	if err := o.configureOutput(start, p.Engine()); err != nil {
		return err
	}
	if err := p.Play(start, songs...); err != nil {
		return err
	}
	var path func() player.SignalPath
	if o.layout != "" {
		path = p.Engine().SignalPath
	}
	return wait(ctx, p, audio.Err, o.duration, out, path)
}

func (o options) configureOutput(ctx context.Context, engine *player.Engine) error {
	engine.SetVolume(o.volume)
	if o.device != "" {
		route, done := context.WithTimeout(ctx, 5*time.Second)
		err := engine.SetOutput(route, player.OutputOptions{DeviceID: o.device})
		done()
		if err != nil {
			return errors.Join(audio.ErrDevice, err)
		}
	}
	return ctx.Err()
}
