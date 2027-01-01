package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/damonto/euicc-go/lpa"
	"github.com/damonto/euicc-go/sgp22"
	"github.com/damonto/ts43-go"
)

type profileInstaller struct {
	client *lpa.Client
	reader *bufio.Reader
	out    io.Writer
}

func (installer profileInstaller) download(ctx context.Context, cfg ts43.DownloadConfig) (string, error) {
	ac, err := ts43ActivationCode(cfg)
	if err != nil {
		return "", err
	}
	device := lpa.DeviceInfo{IMEI: cfg.IMEI}
	return installer.install(ctx, device, cfg.ProfileICCID, func(opts *lpa.DownloadOptions) (*lpa.ProfileResult, error) {
		return installer.client.DownloadProfile(ctx, ac, opts)
	})
}

func (installer profileInstaller) install(ctx context.Context, device lpa.DeviceInfo, fallbackICCID string, download func(*lpa.DownloadOptions) (*lpa.ProfileResult, error)) (string, error) {
	lastSequence, err := lastNotificationSequence(ctx, installer.client)
	if err != nil {
		return "", err
	}
	result, err := download(downloadOptions(installer.reader, installer.out, device))
	if result != nil && err != nil {
		err = retryDownloadNotifications(ctx, err, installer.client.SendNotifications)
	}
	if err != nil {
		return "", err
	}
	iccid, err := installedICCID(installer.reader, installer.out, fallbackICCID, result)
	if err != nil {
		return "", err
	}
	if err := installer.client.EnableProfile(ctx, iccid, true); err != nil {
		return "", fmt.Errorf("enable profile: %w", err)
	}
	if err := sendNotificationsAfter(ctx, installer.client, lastSequence); err != nil {
		return "", err
	}
	return iccid.String(), nil
}

func downloadOptions(reader *bufio.Reader, w io.Writer, device lpa.DeviceInfo) *lpa.DownloadOptions {
	return &lpa.DownloadOptions{
		Device: device,
		OnProgress: func(stage lpa.DownloadStage) {
			fmt.Fprintln(w, stage)
		},
		Confirm: func(ctx context.Context, metadata *sgp22.ProfileInfo, strong bool) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if strong {
				fmt.Fprintln(w, "Strong confirmation requires a trusted device prompt.")
				return lpa.ErrPostponed
			}
			fmt.Fprintf(w, "Confirm download of profile %s with ICCID %s\n", metadata.ProfileName, metadata.ICCID)
			answer, err := prompt(reader, w, "Type yes to download: ")
			if err != nil {
				return fmt.Errorf("%w: read confirmation: %w", lpa.ErrPostponed, err)
			}
			switch strings.ToLower(answer) {
			case "yes":
				return nil
			case "no":
				return lpa.ErrRejected
			default:
				return lpa.ErrPostponed
			}
		},
		GetConfirmationCode: func(ctx context.Context) (string, error) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			return prompt(reader, w, "Confirmation code: ")
		},
	}
}

func retryDownloadNotifications(ctx context.Context, downloadErr error, sendNotifications func(context.Context) error) error {
	failure, ok := downloadErr.(*lpa.OperationError)
	if !ok || failure.Notification == nil {
		return downloadErr
	}
	if err := sendNotifications(ctx); err != nil {
		latest := *failure
		latest.Notification = err
		return &notificationRetryError{latest: &latest, previous: downloadErr}
	}
	return failure.WithoutNotification()
}

// The installation result is final. Report the latest delivery attempt, while
// keeping errors from both attempts available to errors.Is and errors.As.
type notificationRetryError struct {
	latest   *lpa.OperationError
	previous error
}

func (e *notificationRetryError) Error() string {
	return e.latest.Error()
}

func (e *notificationRetryError) Unwrap() []error {
	return []error{e.latest, e.previous}
}

func ts43ActivationCode(cfg ts43.DownloadConfig) (*lpa.ActivationCode, error) {
	if cfg.ActivationCode != "" {
		var ac lpa.ActivationCode
		if err := ac.UnmarshalText([]byte(cfg.ActivationCode)); err != nil {
			return nil, err
		}
		return &ac, nil
	}
	if cfg.SMDPFQDN == "" {
		return nil, errors.New("TS.43 download config does not contain activation code or SM-DP+")
	}
	address, err := httpsURL(cfg.SMDPFQDN)
	if err != nil {
		return nil, err
	}
	return &lpa.ActivationCode{
		SMDP:       address,
		MatchingID: cfg.MatchingID,
	}, nil
}

func installedICCID(reader *bufio.Reader, w io.Writer, fallback string, result *lpa.ProfileResult) (sgp22.ICCID, error) {
	if result == nil || !result.Installed || result.Installation == nil {
		return nil, errors.New("eUICC did not confirm profile installation")
	}
	if notification := result.Installation.Notification; notification != nil && len(notification.ICCID) > 0 {
		return notification.ICCID, nil
	}
	if fallback == "" {
		answer, err := prompt(reader, w, "Installed ICCID: ")
		if err != nil {
			return nil, err
		}
		fallback = answer
	}
	iccid, err := sgp22.NewICCID(fallback)
	if err != nil {
		return nil, fmt.Errorf("encode installed ICCID: %w", err)
	}
	return iccid, nil
}

func lastNotificationSequence(ctx context.Context, client *lpa.Client) (sgp22.SequenceNumber, error) {
	notifications, err := client.ListNotification(ctx)
	if err != nil {
		return 0, fmt.Errorf("list notifications before download: %w", err)
	}
	return maxNotificationSequence(notifications), nil
}

func maxNotificationSequence(notifications []*sgp22.NotificationMetadata) sgp22.SequenceNumber {
	const emptyQueue sgp22.SequenceNumber = -1
	maxSequence := emptyQueue
	for _, notification := range notifications {
		if notification != nil {
			maxSequence = max(maxSequence, notification.SequenceNumber)
		}
	}
	return maxSequence
}

func sendNotificationsAfter(ctx context.Context, client *lpa.Client, lastSequence sgp22.SequenceNumber) error {
	notifications, err := client.ListNotification(ctx)
	if err != nil {
		return fmt.Errorf("list notifications after enable: %w", err)
	}
	for _, notification := range notificationsAfter(notifications, lastSequence) {
		if err := sendNotification(ctx, client, notification.SequenceNumber); err != nil {
			return err
		}
	}
	return nil
}

func notificationsAfter(notifications []*sgp22.NotificationMetadata, lastSequence sgp22.SequenceNumber) []*sgp22.NotificationMetadata {
	var out []*sgp22.NotificationMetadata
	for _, notification := range notifications {
		if notification != nil && notification.SequenceNumber > lastSequence {
			out = append(out, notification)
		}
	}
	slices.SortFunc(out, func(left, right *sgp22.NotificationMetadata) int {
		return cmp.Compare(left.SequenceNumber, right.SequenceNumber)
	})
	return out
}

type notificationClient interface {
	RemoveNotificationFromList(ctx context.Context, sequenceNumber sgp22.SequenceNumber) error
	RetrieveNotificationList(ctx context.Context, searchCriteria any) ([]*sgp22.PendingNotification, error)
	HandleNotification(ctx context.Context, pendingNotification *sgp22.PendingNotification) error
}

// Once the server accepts delivery, the card still needs a bounded cleanup
// window to acknowledge it if the caller cancels.
func sendNotification(ctx context.Context, client notificationClient, sequenceNumber sgp22.SequenceNumber) error {
	notifications, err := client.RetrieveNotificationList(ctx, sequenceNumber)
	if err != nil {
		return fmt.Errorf("retrieve notification %d: %w", sequenceNumber, err)
	}
	if len(notifications) != 1 {
		return fmt.Errorf("expected one notification for sequence %d, got %d", sequenceNumber, len(notifications))
	}
	pending := notifications[0]
	if pending == nil || pending.Notification == nil || pending.Notification.SequenceNumber != sequenceNumber {
		return fmt.Errorf("notification metadata does not match sequence %d", sequenceNumber)
	}
	if err := client.HandleNotification(ctx, pending); err != nil {
		return fmt.Errorf("handle notification %d: %w", sequenceNumber, err)
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := client.RemoveNotificationFromList(cleanup, sequenceNumber); err != nil {
		return fmt.Errorf("remove delivered notification %d: %w", sequenceNumber, err)
	}
	return nil
}
