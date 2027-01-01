package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	lpaccid "github.com/damonto/euicc-go/driver/ccid"
	"github.com/damonto/euicc-go/lpa"
	"github.com/damonto/ts43-go"
	sourceccid "github.com/damonto/wwan-go/ccid"
	sourcesim "github.com/damonto/wwan-go/sim"
)

type cliOptions struct {
	CarrierConfigDir          string
	Server                    string
	SourceReader              string
	TargetReader              string
	ListReaders               bool
	Debug                     bool
	UsePost                   bool
	SourceSIMType             ts43.SIMType
	UseTempTokenConversion    bool
	SetTargetTerminalFields   bool
	RestrictOldTerminalFields bool
	UseSMDSDelayedDownload    bool
	Version                   string
	AppName                   string
	TransferType              ts43.TransferType
	Timeout                   time.Duration
	PollInterval              time.Duration
	PollTimeout               time.Duration
	AutoRetry511Limit         int
	AutoRetry511LimitSet      bool
	SourceDevice              ts43.Device
	TargetDevice              ts43.Device
}

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintf(os.Stderr, "esim-transfer: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) (err error) {
	opts, err := parseFlags(args, stderr)
	if err != nil {
		return err
	}

	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{
		Level: logLevel(opts.Debug),
	}))
	slog.SetDefault(logger)

	if opts.ListReaders {
		return printReaders(stdout)
	}
	if err := opts.validate(); err != nil {
		return err
	}

	var entitlements *ts43.EntitlementConfigs
	if opts.CarrierConfigDir != "" {
		entitlement, err := os.ReadFile(filepath.Join(opts.CarrierConfigDir, "entitlement.json"))
		if err != nil {
			return err
		}
		entitlements = new(ts43.EntitlementConfigs)
		if err := json.Unmarshal(entitlement, entitlements); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	reader := bufio.NewReader(stdin)
	sourceReaders, err := sourceccid.ListReaders(ctx)
	if err != nil {
		return fmt.Errorf("source readers: %w", err)
	}
	sourceReader, err := chooseReader(reader, stdout, sourceReaders, opts.SourceReader, "source")
	if err != nil {
		return err
	}

	sourceCard, err := openSIM(ctx, sourceReader, logger)
	if err != nil {
		return fmt.Errorf("open source SIM: %w", err)
	}
	sourceChannel := &readerChannel{card: sourceCard}
	defer func() {
		if closeErr := sourceChannel.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close source reader: %w", closeErr))
		}
	}()

	targetReaders, err := sourceccid.ListReaders(ctx)
	if err != nil {
		return fmt.Errorf("target readers: %w", err)
	}
	targetReader, err := chooseReaderWithDefault(reader, stdout, targetReaders, opts.TargetReader, "target", defaultReaderIndex(targetReaders, sourceReader), sourceReader)
	if err != nil {
		return err
	}

	lpaClient, err := lpa.New(ctx, &lpa.Options{
		Channel: lpaccid.NewWithReader(targetReader),
		Logger:  logger,
		Timeout: opts.Timeout,
	})
	if err != nil {
		return fmt.Errorf("create LPA client: %w", err)
	}
	closeTargetLPA := func() error {
		if lpaClient == nil {
			return nil
		}
		active := lpaClient
		lpaClient = nil
		return active.Close()
	}
	defer func() {
		if closeErr := closeTargetLPA(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close target LPA: %w", closeErr))
		}
	}()
	targetChannel := &readerChannel{
		releaseLPA: closeTargetLPA,
		open:       func(ctx context.Context) (simConnection, error) { return openSIM(ctx, targetReader, logger) },
	}
	defer func() {
		if closeErr := targetChannel.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close target SIM: %w", closeErr))
		}
	}()

	var sourceLPAClient *lpa.Client
	defer func() {
		if sourceLPAClient != nil {
			if closeErr := sourceLPAClient.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("close source LPA client: %w", closeErr))
			}
		}
	}()
	sourceLPA := func(ctx context.Context) (*lpa.Client, error) {
		if sourceLPAClient != nil {
			return sourceLPAClient, nil
		}
		err := sourceChannel.Close()
		if err != nil {
			return nil, fmt.Errorf("close source TS.43 reader before source LPA: %w", err)
		}
		sourceClient, err := lpa.New(ctx, &lpa.Options{
			Channel: lpaccid.NewWithReader(sourceReader),
			Logger:  logger,
			Timeout: opts.Timeout,
		})
		if err != nil {
			return nil, fmt.Errorf("create source LPA client: %w", err)
		}
		sourceLPAClient = sourceClient
		return sourceLPAClient, nil
	}

	if opts.TargetDevice.EID == "" {
		eid, err := lpaClient.EID(ctx)
		if err != nil {
			return fmt.Errorf("read target EID: %w", err)
		}
		opts.TargetDevice.EID = fmt.Sprintf("%X", eid)
	}
	fmt.Fprintf(stdout, "source_reader=%s\n", sourceReader)
	fmt.Fprintf(stdout, "target_reader=%s\n", targetReader)
	fmt.Fprintf(stdout, "target_eid=%s\n", opts.TargetDevice.EID)

	client, err := ts43.New(&ts43.Config{
		Entitlements: entitlements,
		Logger:       logger,
		Entitlement: ts43.Entitlement{
			Server:                    opts.Server,
			Version:                   opts.Version,
			UsePost:                   opts.UsePost,
			SourceSIMType:             opts.SourceSIMType,
			TransferType:              opts.TransferType,
			UseTempTokenConversion:    opts.UseTempTokenConversion,
			SetTargetTerminalFields:   opts.SetTargetTerminalFields,
			RestrictOldTerminalFields: opts.RestrictOldTerminalFields,
			AppName:                   opts.AppName,
			Timeout:                   opts.Timeout,
			PollInterval:              opts.PollInterval,
			PollTimeout:               opts.PollTimeout,
			AutoRetry511Limit:         opts.AutoRetry511Limit,
			AutoRetry511LimitSet:      opts.AutoRetry511LimitSet,
			UseSMDSDelayedDownload:    opts.UseSMDSDelayedDownload,
		},
		Source: ts43.Endpoint{
			Channel: sourceChannel,
			Device:  opts.SourceDevice,
		},
		Target: ts43.Endpoint{
			Channel: targetChannel,
			Device:  opts.TargetDevice,
		},
	})
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()

	return runTransfer(ctx, reader, stdout, client, transferReaders{sourceLPA: sourceLPA, targetLPA: lpaClient, targetSIM: targetChannel})
}

type simConnection interface {
	ts43.Channel
	io.Closer
}

type readerChannel struct {
	card       simConnection
	open       func(context.Context) (simConnection, error)
	releaseLPA func() error
}

func (r *readerChannel) connect(ctx context.Context) (simConnection, error) {
	if r.card != nil {
		return r.card, nil
	}
	if r.open == nil {
		return nil, errors.New("SIM reader has been released")
	}
	if r.releaseLPA != nil {
		if err := r.releaseLPA(); err != nil {
			return nil, fmt.Errorf("release target LPA before SIM authentication: %w", err)
		}
		r.releaseLPA = nil
	}
	card, err := r.open(ctx)
	if err != nil {
		return nil, err
	}
	r.card = card
	return card, nil
}

func (r *readerChannel) Identity(ctx context.Context) (*ts43.Identity, error) {
	card, err := r.connect(ctx)
	if err != nil {
		return nil, err
	}
	return card.Identity(ctx)
}

func (r *readerChannel) AuthenticateAKA(ctx context.Context, req *ts43.AKARequest) (*ts43.AKAResponse, error) {
	card, err := r.connect(ctx)
	if err != nil {
		return nil, err
	}
	return card.AuthenticateAKA(ctx, req)
}

func (r *readerChannel) Close() error {
	r.open = nil
	return r.disconnect()
}

func (r *readerChannel) disconnect() error {
	if r.card == nil {
		return nil
	}
	active := r.card
	r.card = nil
	return active.Close()
}

func openSIM(ctx context.Context, name string, logger *slog.Logger) (*ts43.Source, error) {
	device, err := sourceccid.Open(ctx, name)
	if err != nil {
		return nil, err
	}
	reader, err := sourcesim.NewReader(device)
	if err != nil {
		return nil, errors.Join(err, device.Close())
	}
	card, err := sourcesim.New(ctx, reader, logger)
	if err != nil {
		return nil, errors.Join(err, reader.Close())
	}
	source, err := ts43.NewSource(card)
	if err != nil {
		return nil, errors.Join(err, card.Close())
	}
	return source, nil
}

func parseFlags(args []string, stderr io.Writer) (cliOptions, error) {
	var opts cliOptions
	opts.Version = "9.0"
	opts.AppName = "androidTransfer"
	opts.Timeout = 30 * time.Second
	opts.PollInterval = 30 * time.Second
	opts.PollTimeout = 10 * time.Minute

	fs := flag.NewFlagSet("esim-transfer", flag.ContinueOnError)
	// main reports parse errors. Print usage only for an explicit help request.
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}

	fs.StringVar(&opts.CarrierConfigDir, "carrier-config-dir", "", "directory containing caller-supplied entitlement.json")
	fs.StringVar(&opts.Server, "server", "", "TS.43 entitlement server URL")
	fs.StringVar(&opts.SourceDevice.IMEI, "source-imei", "", "source device IMEI")
	fs.StringVar(&opts.TargetDevice.IMEI, "target-imei", "", "target device IMEI")
	fs.StringVar(&opts.SourceReader, "source-reader", "", "source SIM CCID reader name")
	fs.StringVar(&opts.TargetReader, "target-reader", "", "target eUICC CCID reader name")
	fs.BoolVar(&opts.ListReaders, "list-readers", false, "list available CCID readers and exit")
	fs.BoolVar(&opts.Debug, "debug", false, "enable debug logging")

	fs.StringVar(&opts.SourceDevice.EID, "source-eid", "", "source device EID")
	fs.StringVar(&opts.SourceDevice.Vendor, "source-vendor", "", "source device vendor")
	fs.StringVar(&opts.SourceDevice.Model, "source-model", "", "source device model")
	fs.StringVar(&opts.SourceDevice.SoftwareVersion, "source-software", "", "source device software version")
	fs.StringVar(&opts.TargetDevice.EID, "target-eid", "", "target eUICC EID; read from target if empty")
	fs.StringVar(&opts.TargetDevice.Vendor, "target-vendor", "", "target device vendor")
	fs.StringVar(&opts.TargetDevice.Model, "target-model", "", "target device model")
	fs.StringVar(&opts.TargetDevice.SoftwareVersion, "target-software", "", "target device software version")

	fs.StringVar(&opts.Version, "version", opts.Version, "TS.43 entitlement version")
	fs.StringVar(&opts.AppName, "app-name", opts.AppName, "TS.43 app name")
	fs.BoolVar(&opts.UsePost, "use-post", false, "send TS.43 service entitlement requests with POST")
	sourcePSIM := false
	fs.BoolVar(&sourcePSIM, "source-psim", false, "source subscription is pSIM; otherwise eSIM")
	fs.BoolVar(&opts.UseTempTokenConversion, "use-temp-token-conversion", false, "use temporary token for pSIM-to-eSIM conversion")
	fs.BoolVar(&opts.SetTargetTerminalFields, "set-target-terminal-fields", false, "carrier entitlement setTargetTerminalFields value")
	fs.BoolVar(&opts.RestrictOldTerminalFields, "restrict-old-terminal-fields", false, "restrict source IDs to GMS types 3/6/7/9 for transfer and 7/9 for update")
	fs.TextVar(&opts.TransferType, "transfer-type", ts43.TransferTypeDisabled, "TS.43 transfer type from carrier config; Vodafone CZ uses 2 for pSIM and 3 for eSIM")
	fs.BoolVar(&opts.UseSMDSDelayedDownload, "use-smds-delayed-download", false, "handle delayed download through SM-DS discovery")
	fs.DurationVar(&opts.Timeout, "timeout", opts.Timeout, "HTTP request timeout")
	fs.DurationVar(&opts.PollInterval, "poll-interval", opts.PollInterval, "default TS.43 polling interval")
	fs.DurationVar(&opts.PollTimeout, "poll-timeout", opts.PollTimeout, "TS.43 polling timeout")
	fs.IntVar(&opts.AutoRetry511Limit, "auto-retry-511", 0, "override automatic HTTP 511 retries (0 disables retries)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(stderr)
			fmt.Fprintf(stderr, "Usage: %s -source-imei IMEI -target-imei IMEI [flags]\n", fs.Name())
			fmt.Fprintln(stderr, "")
			fmt.Fprintln(stderr, "When -server is omitted, -carrier-config-dir supplies the records matched against the source SIM identity.")
			fmt.Fprintln(stderr, "Use -source-psim for pSIM sources so discovery can select the carrier pSIM transfer type.")
			fmt.Fprintln(stderr, "The selected source reader is treated as the source profile; no source profile list is built.")
			fmt.Fprintln(stderr, "")
			fs.PrintDefaults()
		}
		return cliOptions{}, err
	}
	if fs.NArg() > 0 {
		return cliOptions{}, fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	fs.Visit(func(option *flag.Flag) {
		if option.Name == "auto-retry-511" {
			opts.AutoRetry511LimitSet = true
		}
	})
	if sourcePSIM {
		opts.SourceSIMType = ts43.SIMTypePSIM
	}
	return opts, nil
}

func (opts cliOptions) validate() error {
	if opts.SourceDevice.IMEI == "" {
		return errors.New("source IMEI is required")
	}
	if opts.TargetDevice.IMEI == "" {
		return errors.New("target IMEI is required")
	}
	return nil
}

func logLevel(debug bool) slog.Level {
	if debug {
		return slog.LevelDebug
	}
	return slog.LevelInfo
}

func printReaders(w io.Writer) error {
	readers, err := sourceccid.ListReaders(context.Background())
	if err != nil {
		return err
	}
	for i := range len(readers) {
		fmt.Fprintln(w, readerDisplayName(i, readers[i]))
	}
	return nil
}

func chooseReader(reader *bufio.Reader, w io.Writer, readers []string, requested, label string) (string, error) {
	return chooseReaderWithDefault(reader, w, readers, requested, label, 0, "")
}

func chooseReaderWithDefault(reader *bufio.Reader, w io.Writer, readers []string, requested, label string, defaultIndex int, unavailable string) (string, error) {
	if requested != "" {
		if !contains(readers, requested) {
			return "", fmt.Errorf("%s reader %q is not available", label, requested)
		}
		if requested == unavailable {
			return "", fmt.Errorf("%s reader must be different from source reader %q", label, unavailable)
		}
		return requested, nil
	}
	if len(readers) == 0 {
		return "", errors.New("no CCID readers found")
	}
	if !hasSelectableReader(readers, unavailable) {
		return "", fmt.Errorf("%s reader must be different from source reader %q", label, unavailable)
	}
	if defaultIndex < 0 || defaultIndex >= len(readers) || readers[defaultIndex] == unavailable {
		defaultIndex = firstSelectableReader(readers, unavailable)
	}
	fmt.Fprintf(w, "\nChoose %s reader:\n", label)
	for i := range len(readers) {
		fmt.Fprintln(w, readerDisplayName(i, readers[i]))
	}
	for {
		answer, err := prompt(reader, w, fmt.Sprintf("%s reader [%d]: ", label, defaultIndex+1))
		if err != nil {
			return "", fmt.Errorf("choose %s reader: %w", label, err)
		}
		if answer == "" {
			return readers[defaultIndex], nil
		}
		index, err := parsePositiveIndex(answer, len(readers))
		if err != nil {
			fmt.Fprintf(w, "Choose a reader number between 1 and %d.\n", len(readers))
			continue
		}
		if readers[index] == unavailable {
			fmt.Fprintf(w, "%s reader must be different from source reader.\n", label)
			continue
		}
		return readers[index], nil
	}
}

func readerDisplayName(index int, name string) string {
	return fmt.Sprintf("%d. %s", index+1, name)
}

func defaultReaderIndex(readers []string, unavailable string) int {
	if len(readers) > 1 && readers[0] == unavailable {
		return 1
	}
	return 0
}

func hasSelectableReader(readers []string, unavailable string) bool {
	return firstSelectableReader(readers, unavailable) >= 0
}

func firstSelectableReader(readers []string, unavailable string) int {
	for i, reader := range readers {
		if reader != unavailable {
			return i
		}
	}
	return -1
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

func parsePositiveIndex(answer string, length int) (int, error) {
	index, err := strconv.Atoi(answer)
	if err != nil {
		return 0, err
	}
	if index < 1 || index > length {
		return 0, fmt.Errorf("index %d is out of range", index)
	}
	return index - 1, nil
}

func prompt(reader *bufio.Reader, w io.Writer, label string) (string, error) {
	fmt.Fprint(w, label)
	line, err := reader.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}
