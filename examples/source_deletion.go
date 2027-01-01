package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/damonto/euicc-go/sgp22"
	"github.com/damonto/ts43-go"
)

var errSourceProfileDeletionDeclined = errors.New("source profile deletion declined")

type profileDeletionClient interface {
	notificationClient
	ProfileDetails(ctx context.Context, iccid sgp22.ICCID) (*sgp22.ProfileInfo, error)
	DisableProfile(ctx context.Context, identifier any, refresh bool) error
	DeleteProfile(ctx context.Context, identifier any) error
	ListNotification(ctx context.Context, filters ...sgp22.NotificationEvent) ([]*sgp22.NotificationMetadata, error)
}

func deleteSourceProfile(ctx context.Context, reader *bufio.Reader, w io.Writer, client profileDeletionClient, event ts43.SourceProfileDeletionEvent) error {
	if event.ICCID == "" {
		return errors.New("source profile ICCID is required")
	}
	iccid, err := sgp22.NewICCID(event.ICCID)
	if err != nil {
		return fmt.Errorf("encode source ICCID: %w", err)
	}
	lastSequence, err := lastDeleteNotificationSequence(ctx, client)
	if err != nil {
		return err
	}
	profile, err := client.ProfileDetails(ctx, iccid)
	if err != nil {
		return fmt.Errorf("read source profile: %w", err)
	}
	if profile.ProfilePolicyRules.DeletionNotAllowed || (profile.ProfileState == sgp22.ProfileEnabled && profile.ProfilePolicyRules.DisablingNotAllowed) {
		return sgp22.ErrPolicyNotAllowed
	}
	confirmed, err := confirmSourceProfileDeletion(reader, w, profile.ICCID.String())
	if err != nil {
		return err
	}
	if !confirmed {
		return errSourceProfileDeletionDeclined
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	switch profile.ProfileState {
	case sgp22.ProfileEnabled:
		if err := client.DisableProfile(ctx, iccid, true); err != nil {
			return fmt.Errorf("disable source profile: %w", err)
		}
		if err := waitForDisabledProfile(ctx, client, iccid); err != nil {
			return err
		}
	case sgp22.ProfileDisabled:
	default:
		return errors.New("unknown source profile state")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := client.DeleteProfile(ctx, iccid); err != nil {
		return fmt.Errorf("delete source profile: %w", err)
	}
	return sendDeleteNotificationsAfter(ctx, client, lastSequence, iccid)
}

func waitForDisabledProfile(ctx context.Context, client profileDeletionClient, iccid sgp22.ICCID) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for source profile to disable: %w", errors.Join(ctx.Err(), lastErr))
		case <-ticker.C:
			profile, err := client.ProfileDetails(ctx, iccid)
			lastErr = err
			if err == nil && profile.ProfileState == sgp22.ProfileDisabled {
				return nil
			}
		}
	}
}

func confirmSourceProfileDeletion(reader *bufio.Reader, w io.Writer, iccid string) (bool, error) {
	for {
		answer, err := prompt(reader, w, fmt.Sprintf("Permanently delete source profile %s and lose its cellular service? [y/N] ", iccid))
		if err != nil {
			return false, err
		}
		switch strings.ToLower(answer) {
		case "y", "yes":
			return true, nil
		case "", "n", "no":
			return false, nil
		default:
			fmt.Fprintln(w, "Answer yes or no.")
		}
	}
}

func lastDeleteNotificationSequence(ctx context.Context, client profileDeletionClient) (sgp22.SequenceNumber, error) {
	notifications, err := client.ListNotification(ctx, sgp22.NotificationEventDelete)
	if err != nil {
		return 0, fmt.Errorf("list delete notifications before source deletion: %w", err)
	}
	return maxNotificationSequence(notifications), nil
}

func sendDeleteNotificationsAfter(ctx context.Context, client profileDeletionClient, lastSequence sgp22.SequenceNumber, iccid sgp22.ICCID) error {
	notifications, err := client.ListNotification(ctx, sgp22.NotificationEventDelete)
	if err != nil {
		return fmt.Errorf("list delete notifications after source deletion: %w", err)
	}
	var sent bool
	for _, notification := range notificationsAfter(notifications, lastSequence) {
		if notification.ProfileManagementOperation != sgp22.NotificationEventDelete || !bytes.Equal(notification.ICCID, iccid) {
			continue
		}
		if err := sendNotification(ctx, client, notification.SequenceNumber); err != nil {
			return err
		}
		sent = true
	}
	if !sent {
		return fmt.Errorf("delete notification for source ICCID %s is missing", iccid)
	}
	return nil
}
