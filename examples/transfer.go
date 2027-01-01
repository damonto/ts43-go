package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/damonto/euicc-go/lpa"
	"github.com/damonto/euicc-go/sgp22"
	"github.com/damonto/ts43-go"
)

type transferReaders struct {
	sourceLPA func(context.Context) (*lpa.Client, error)
	targetLPA *lpa.Client
	targetSIM *readerChannel
}

func (readers transferReaders) retry(ctx context.Context, client *ts43.Client, result *ts43.Result, previous error) (*ts43.Result, error) {
	if result.State == ts43.StatePendingActivation && errors.Is(previous, ts43.ErrSIMChanged) && readers.targetSIM != nil {
		if err := readers.targetSIM.disconnect(); err != nil {
			return result, errors.Join(previous, fmt.Errorf("release previous target SIM: %w", err))
		}
	}
	return client.Continue(ctx, result, ts43.ContinueRequest{})
}

func runTransfer(ctx context.Context, reader *bufio.Reader, w io.Writer, client *ts43.Client, readers transferReaders) error {
	installer := profileInstaller{client: readers.targetLPA, reader: reader, out: w}
	result, transferErr := client.Transfer(ctx)
	for {
		if transferErr != nil {
			var denied *ts43.CarrierDeniedError
			if ctx.Err() != nil || result == nil || errors.Is(transferErr, ts43.ErrWebsheetDismissed) || errors.As(transferErr, &denied) ||
				(result.State != ts43.StatePendingConfiguration && result.State != ts43.StatePendingActivation) {
				return transferErr
			}
			fmt.Fprintln(w, transferErr)
			answer, err := prompt(reader, w, "Retry the pending carrier operation? [y/N] ")
			if err != nil || !(strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes")) {
				return transferErr
			}
			result, transferErr = readers.retry(ctx, client, result, transferErr)
			continue
		}
		switch event := result.Event.(type) {
		case ts43.UserInputEvent:
			answer, err := ts43UserInput(reader, w, event)
			if err != nil {
				return err
			}
			result, transferErr = client.Continue(ctx, result, ts43.ContinueRequest{UserInput: answer})
		case ts43.WebsheetEvent:
			callback, err := ts43Websheet(reader, w, event)
			if err != nil {
				return err
			}
			result, transferErr = client.Continue(ctx, result, ts43.ContinueRequest{Websheet: callback})
		case ts43.SourceProfileDeletionEvent:
			if readers.sourceLPA == nil {
				return errors.New("source LPA client factory is required")
			}
			sourceClient, err := readers.sourceLPA(ctx)
			if err != nil {
				return err
			}
			if err := deleteSourceProfile(ctx, reader, w, sourceClient, event); err != nil {
				return err
			}
			result, transferErr = client.Continue(ctx, result, ts43.ContinueRequest{SourceProfileDeleted: true})
		case ts43.DownloadReadyEvent:
			iccid, err := installer.download(ctx, event.Config)
			if err != nil {
				return err
			}
			result, transferErr = client.CompleteActivation(ctx, result, ts43.ActivationResult{ICCID: iccid})
		case ts43.SMDSDiscoveryEvent:
			iccid, err := installer.discover(ctx, event)
			if err != nil {
				return err
			}
			result, transferErr = client.CompleteActivation(ctx, result, ts43.ActivationResult{ICCID: iccid})
		case ts43.ConfigurationPendingEvent:
			fmt.Fprintln(w, "Waiting for the carrier to prepare download configuration.")
			if _, err := prompt(reader, w, "After the carrier signals readiness, press Enter to check again: "); err != nil {
				return err
			}
			result, transferErr = client.Continue(ctx, result, ts43.ContinueRequest{})
		case ts43.ActivationPendingEvent:
			fmt.Fprintf(w, "TS.43 activation is pending for ICCID %s.\n", event.ICCID)
			if _, err := prompt(reader, w, "After the carrier signals readiness, press Enter to check again: "); err != nil {
				return err
			}
			result, transferErr = client.Continue(ctx, result, ts43.ContinueRequest{})
		case ts43.DismissEvent:
			fmt.Fprintf(w, "TS.43 transfer dismissed by carrier; subscription_result=%d\n", event.SubscriptionResult)
			return nil
		case ts43.DoneEvent:
			fmt.Fprintln(w, "TS.43 transfer completed")
			return nil
		default:
			return fmt.Errorf("unexpected TS.43 event %T", result.Event)
		}
	}
}

func (installer profileInstaller) discover(ctx context.Context, event ts43.SMDSDiscoveryEvent) (string, error) {
	if event.TargetIMEI == "" {
		return "", errors.New("target IMEI is required for SM-DS discovery")
	}
	address, err := ts43SMDSAddress(ctx, installer.reader, installer.out, installer.client)
	if err != nil {
		return "", err
	}

	fmt.Fprintln(installer.out)
	fmt.Fprintln(installer.out, "Carrier requested delayed download through SM-DS discovery.")
	fmt.Fprintf(installer.out, "source_iccid=%s\n", event.SourceICCID)
	fmt.Fprintf(installer.out, "target_eid=%s\n", event.TargetEID)
	fmt.Fprintf(installer.out, "target_imei=%s\n", event.TargetIMEI)
	fmt.Fprintf(installer.out, "smds=%s\n", address.Host)

	device := lpa.DeviceInfo{IMEI: event.TargetIMEI}
	entries, err := installer.client.Discovery(ctx, address, device, "")
	if err != nil {
		return "", fmt.Errorf("discover SM-DS profiles: %w", err)
	}
	entry, err := selectSMDSProfile(ctx, installer.reader, installer.out, entries)
	if err != nil {
		return "", err
	}
	return installer.install(ctx, device, "", func(opts *lpa.DownloadOptions) (*lpa.ProfileResult, error) {
		return processSMDSEvent(ctx, installer.reader, installer.out, installer.client, entry, opts)
	})
}

type smdsEventProcessor interface {
	ProcessEvent(ctx context.Context, entry sgp22.EventEntry, opts *lpa.DownloadOptions) (*lpa.ProfileResult, error)
}

func processSMDSEvent(ctx context.Context, reader *bufio.Reader, w io.Writer, client smdsEventProcessor, entry sgp22.EventEntry, opts *lpa.DownloadOptions) (*lpa.ProfileResult, error) {
	visited := make(map[[3]string]bool)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		key := [3]string{strings.ToLower(entry.Address), entry.SourceOID, entry.EventID}
		if visited[key] {
			return nil, errors.New("SM-DS returned a previously selected event")
		}
		visited[key] = true
		result, err := client.ProcessEvent(ctx, entry, opts)
		if err != nil || result == nil || result.Events == nil {
			return result, err
		}
		entry, err = selectSMDSProfile(ctx, reader, w, result.Events)
		if err != nil {
			return nil, err
		}
	}
}

func ts43SMDSAddress(ctx context.Context, reader *bufio.Reader, w io.Writer, client *lpa.Client) (*url.URL, error) {
	addresses, err := client.EUICCConfiguredAddresses(ctx)
	if err != nil {
		return nil, fmt.Errorf("read eUICC configured addresses: %w", err)
	}
	address := addresses.RootSMDSAddress
	if address == "" {
		address, err = prompt(reader, w, "SM-DS address [lpa.ds.gsma.com]: ")
		if err != nil {
			return nil, err
		}
		if address == "" {
			address = "lpa.ds.gsma.com"
		}
	}
	return httpsURL(address)
}

func httpsURL(address string) (*url.URL, error) {
	if strings.Contains(address, "://") {
		u, err := url.Parse(address)
		if err != nil {
			return nil, err
		}
		if u.Scheme == "" {
			u.Scheme = "https"
		}
		if u.Host == "" {
			return nil, errors.New("address host is required")
		}
		return u, nil
	}
	return &url.URL{Scheme: "https", Host: address}, nil
}

func selectSMDSProfile(ctx context.Context, reader *bufio.Reader, w io.Writer, entries []sgp22.EventEntry) (sgp22.EventEntry, error) {
	if err := ctx.Err(); err != nil {
		return sgp22.EventEntry{}, err
	}
	switch len(entries) {
	case 0:
		return sgp22.EventEntry{}, errors.New("SM-DS returned no profiles")
	case 1:
		entry := entries[0]
		fmt.Fprintf(w, "Discovered profile: %s, URL: %s\n", entry.EventID, entry.Address)
		return entry, nil
	}
	for index, entry := range entries {
		fmt.Fprintf(w, "%d. EventID: %s, URL: %s\n", index+1, entry.EventID, entry.Address)
	}
	for ctx.Err() == nil {
		answer, err := prompt(reader, w, "Profile number: ")
		if err != nil {
			return sgp22.EventEntry{}, err
		}
		index, err := parsePositiveIndex(answer, len(entries))
		if err != nil {
			fmt.Fprintln(w, "Choose one of the discovered profiles.")
			continue
		}
		return entries[index], nil
	}
	return sgp22.EventEntry{}, ctx.Err()
}

func ts43UserInput(reader *bufio.Reader, w io.Writer, event ts43.UserInputEvent) (*ts43.UserInputResult, error) {
	if event.Message.Title != "" {
		fmt.Fprintln(w, event.Message.Title)
	}
	if event.Message.Text != "" {
		fmt.Fprintln(w, event.Message.Text)
	}
	answer := ts43.UserInputResult{Button: ts43.MessageButtonAccepted}
	if event.Message.AcceptFreeText {
		label := event.Message.AcceptFreeTextHint
		if label == "" {
			label = "Response"
		}
		response, err := prompt(reader, w, label+": ")
		if err != nil {
			return nil, err
		}
		answer.Response = response
	}
	if event.Message.RejectButton {
		button, err := prompt(reader, w, "Accept? [Y/n] ")
		if err != nil {
			return nil, err
		}
		button = strings.ToLower(button)
		if button == "n" || button == "no" {
			answer.Button = ts43.MessageButtonRejected
		}
	}
	return &answer, nil
}
