// Command amcore is a pure-Go Apple Music SDK client without audio dependencies.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/download"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	args := os.Args[2:]
	var err error
	switch cmd {
	case "identity":
		err = cmdIdentity(args)
	case "device":
		err = cmdDevice(args)
	case "accounts":
		err = cmdAccounts(args)
	case "login":
		err = cmdLogin(args)
	case "check":
		err = cmdCheck(args)
	case "slots":
		err = cmdSlots(args)
	case "unbind":
		err = cmdUnbind(args)
	case "search", "download", "library", "replay", "run":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		if cmd == "run" {
			err = cmdRun(ctx, args)
		} else {
			err = cmdSDK(ctx, cmd, args, os.Stdout)
		}
		stop()
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintln(os.Stderr, "unknown command")
		usage()
		os.Exit(2)
	}
	if errors.Is(err, flag.ErrHelp) {
		usage()
		return
	}
	if errors.Is(err, errUsage) {
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `amcore — pure-Go native Apple Music core CLI

Music (JSON output):
  amcore search <term> [--storefront <cc>]
  amcore download <song-id> [--quality efficient|high|lossless|hires] [--out <file.m4a>] [--overwrite]
  amcore library songs [--limit 1..100] [--offset <n>]
  amcore replay

Use --state <dir> (default ~/.amcore) and --account <id|email|region> to select a login.
Search with --storefront is anonymous. Song IDs can be catalog IDs or library IDs (i.*).
For playback and audio devices use amplay. Slots are registered account devices.

Account and native tools:
  amcore identity --username <email> | --android-id <16hex>
  amcore device verify --state <dir>
  amcore device migrate-wrapper <src> --state <dir> [--overwrite] [--json]
  amcore accounts --state <dir>
  amcore login --state <dir> --username <email> --password <pass>
  amcore check --state <dir> [--account <id|email|region>]
  amcore slots --state <dir> [--account <id|email|region>]
  amcore unbind --state <dir> --guid <guid> [--account <id|email|region>]
  amcore run <url-or-adamId> --state <dir> [--account <selector>] [--quality alac|hires|lossless|aac|atmos] [--out <file.m4a>]`)
}

func defaultStateDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "state"
	}
	return filepath.Join(home, ".amcore")
}

func cmdIdentity(args []string) error {
	fs := flag.NewFlagSet("identity", flag.ExitOnError)
	user := fs.String("username", "", "Apple ID username/email")
	aid := fs.String("android-id", "", "16-hex Android ID")
	_ = fs.Parse(args)
	var id fairplay.DeviceIdentity
	var err error
	if *aid != "" {
		id, err = fairplay.BuildIdentity(*aid, "", "cli")
	} else if *user != "" {
		id, err = fairplay.IdentityFromUsername(*user)
	} else {
		return errors.New("pass --username or --android-id")
	}
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(id)
}

func cmdDevice(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: amcore device <verify|migrate-wrapper> ...")
	}
	switch args[0] {
	case "verify":
		fs := flag.NewFlagSet("device verify", flag.ExitOnError)
		stateDir := fs.String("state", defaultStateDir(), "state directory")
		_ = fs.Parse(args[1:])
		prof, err := account.LoadProfile(filepath.Join(*stateDir, "device.json"))
		if err != nil {
			return err
		}
		otp, err := prof.OTPHeader(time.Now().Unix())
		if err != nil {
			return err
		}
		fmt.Printf("GUID:       %s\n", prof.GUID)
		fmt.Printf("AndroidID:  %s\n", prof.AndroidID)
		fmt.Printf("Storefront: %s\n", prof.Storefront)
		fmt.Printf("MID:        %s\n", prof.MachineIDHeader())
		fmt.Printf("OTP:        %s\n", otp)
		return nil
	case "migrate-wrapper":
		return cmdDeviceMigrateWrapper(args[1:], os.Stdout, os.Stderr)
	default:
		return errors.New("usage: amcore device <verify|migrate-wrapper> ...")
	}
}

func cmdDeviceMigrateWrapper(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("device migrate-wrapper", flag.ContinueOnError)
	stateDir := fs.String("state", defaultStateDir(), "target state directory")
	overwrite := fs.Bool("overwrite", false, "replace an existing target state directory")
	asJSON := fs.Bool("json", false, "emit JSON result")
	srcDir, err := parseFlags(fs, args, true)
	if err != nil {
		return err
	}
	res, err := account.MigrateWrapper(srcDir, *stateDir, account.WrapperMigrateOptions{
		Overwrite: *overwrite,
	})
	if err != nil {
		return err
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(stderr, "warning: %s\n", w)
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	fmt.Fprintf(stdout, "device migrate-wrapper: verified=yes | precheck=%s (source=%s) | subscriptionStatus=inferred\n",
		res.Precheck.State, res.Precheck.Source)
	return nil
}

func cmdAccounts(args []string) error {
	fs := flag.NewFlagSet("accounts", flag.ExitOnError)
	stateDir := fs.String("state", defaultStateDir(), "state directory")
	_ = fs.Parse(args)
	mgr, err := amcore.Open(*stateDir, amcore.ManagerOptions{})
	if err != nil {
		return err
	}
	defer mgr.Close()
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(mgr.Accounts())
}

func cmdLogin(args []string) error {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	stateDir := fs.String("state", defaultStateDir(), "state directory")
	user := fs.String("username", "", "Apple ID")
	pass := fs.String("password", "", "Password")
	_ = fs.Parse(args)
	mgr, err := amcore.Open(*stateDir, amcore.ManagerOptions{})
	if err != nil {
		return err
	}
	defer mgr.Close()
	res, err := mgr.StartLogin(context.Background(), *user, *pass)
	if err != nil {
		return err
	}
	if res.Status == amcore.LoginStatusNeedsTwoStep {
		fmt.Fprint(os.Stderr, "Enter 6-digit Apple 2FA code: ")
		code, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		res, err = mgr.SubmitTwoFactor(context.Background(), res.LoginID, strings.TrimSpace(code))
		if err != nil {
			return err
		}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(res)
}

func cmdCheck(args []string) error {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	stateDir := fs.String("state", defaultStateDir(), "state directory")
	acct := fs.String("account", "", "account selector")
	_ = fs.Parse(args)
	mgr, err := amcore.Open(*stateDir, amcore.ManagerOptions{})
	if err != nil {
		return err
	}
	defer mgr.Close()
	res, err := mgr.Check(context.Background(), *acct)
	if err != nil {
		return err
	}
	fmt.Printf("OK account=%s region=%s latency=%s\n", res.AccountID, res.Region, res.Latency)
	return nil
}

func cmdSlots(args []string) error {
	fs := flag.NewFlagSet("slots", flag.ExitOnError)
	stateDir := fs.String("state", defaultStateDir(), "state directory")
	acct := fs.String("account", "", "account selector")
	_ = fs.Parse(args)
	mgr, err := amcore.Open(*stateDir, amcore.ManagerOptions{})
	if err != nil {
		return err
	}
	defer mgr.Close()
	list, err := mgr.ListDeviceSlots(context.Background(), *acct)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(list)
}

func cmdUnbind(args []string) error {
	fs := flag.NewFlagSet("unbind", flag.ExitOnError)
	stateDir := fs.String("state", defaultStateDir(), "state directory")
	acct := fs.String("account", "", "account selector")
	guid := fs.String("guid", "", "device slot GUID to unbind")
	_ = fs.Parse(args)
	if strings.TrimSpace(*guid) == "" {
		return errors.New("pass --guid <slot-guid>")
	}
	mgr, err := amcore.Open(*stateDir, amcore.ManagerOptions{})
	if err != nil {
		return err
	}
	defer mgr.Close()
	if err := mgr.RemoveDeviceSlot(context.Background(), *acct, *guid); err != nil {
		return err
	}
	fmt.Printf("Unbound device slot %s\n", *guid)
	return nil
}

func cmdRun(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	stateDir := fs.String("state", defaultStateDir(), "state directory")
	acct := fs.String("account", "", "account selector")
	quality := fs.String("quality", "alac", "quality: alac, hires, lossless, aac, atmos")
	out := fs.String("out", "", "output .m4a path")
	input, err := parseFlags(fs, args, true)
	if err != nil {
		return err
	}
	adamID, err := parseAdamID(input)
	if err != nil {
		return errors.New("expected a track URL or numeric song ID")
	}
	mgr, err := amcore.Open(*stateDir, amcore.ManagerOptions{})
	if err != nil {
		return sdkError(err)
	}
	defer mgr.Close()
	cl, _, err := mgr.Account(*acct)
	if err != nil {
		return sdkError(err)
	}
	outPath := *out
	if outPath == "" {
		outPath = adamID + ".m4a"
	}
	res, err := download.Native(ctx, cl, adamID, *quality, download.File{Path: outPath, Overwrite: true})
	if err != nil {
		return sdkError(err)
	}
	fmt.Printf("Saved %s (%d bytes, %s)\n", res.Path, res.Bytes, res.Title)
	return nil
}
