package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/damonto/euicc-go/lpa"
	"github.com/damonto/euicc-go/sgp22"
	"github.com/damonto/ts43-go"
)

func TestRunTransferPropagatesContinuationErrors(t *testing.T) {
	transportErr := errors.New("carrier connection interrupted")
	sourceLPAErr := errors.New("create source LPA client: reader unavailable")
	tests := []struct {
		name       string
		manageBody string
		input      string
		wantErr    error
		wantCalls  []ts43.Operation
	}{
		{
			name:       "source LPA factory failure",
			manageBody: `{"APPLICATION":{"OperationResult":1,"SubscriptionResult":6}}`,
			wantErr:    sourceLPAErr,
			wantCalls:  []ts43.Operation{"", ts43.OperationCheck, ts43.OperationManage},
		},
		{
			name:       "user input continuation",
			manageBody: `<wap-provisioningdoc><characteristic type="APPLICATION"><parm name="OperationResult" value="1"/><parm name="SubscriptionResult" value="8"/><characteristic type="MSG"><parm name="Message" value="Confirm transfer"/></characteristic></characteristic></wap-provisioningdoc>`,
			wantErr:    transportErr,
			wantCalls:  []ts43.Operation{"", ts43.OperationCheck, ts43.OperationManage, ts43.OperationManage},
		},
		{
			name:       "websheet continuation",
			manageBody: `<wap-provisioningdoc><characteristic type="APPLICATION"><parm name="OperationResult" value="1"/><parm name="SubscriptionResult" value="1"/><parm name="SubscriptionServiceURL" value="https://example.test/websheet"/></characteristic></wap-provisioningdoc>`,
			input:      "DONE AcquireConfiguration\n",
			wantErr:    transportErr,
			wantCalls:  []ts43.Operation{"", ts43.OperationCheck, ts43.OperationManage, ts43.OperationAcquireConf},
		},
		{
			name:       "websheet dismissal",
			manageBody: `<wap-provisioningdoc><characteristic type="APPLICATION"><parm name="OperationResult" value="1"/><parm name="SubscriptionResult" value="1"/><parm name="SubscriptionServiceURL" value="https://example.test/websheet"/></characteristic></wap-provisioningdoc>`,
			input:      "DISMISS\n",
			wantErr:    ts43.ErrWebsheetDismissed,
			wantCalls:  []ts43.Operation{"", ts43.OperationCheck, ts43.OperationManage},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bodies := []string{
				`<wap-provisioningdoc><characteristic type="TOKEN"><parm name="token" value="auth"/></characteristic></wap-provisioningdoc>`,
				`<wap-provisioningdoc><characteristic type="APPLICATION"><parm name="OperationResult" value="1"/><parm name="PrimaryAppEligibility" value="1"/></characteristic></wap-provisioningdoc>`,
				tt.manageBody,
			}
			var calls []ts43.Operation
			client, err := ts43.New(&ts43.Config{
				HTTPClient: transferTestDoer(func(req *http.Request) (*http.Response, error) {
					calls = append(calls, ts43.Operation(req.URL.Query().Get("operation")))
					if len(calls) > len(bodies) {
						return nil, transportErr
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(bodies[len(calls)-1])),
					}, nil
				}),
				Entitlement: ts43.Entitlement{
					Server: "https://example.test/ts43",
				},
				Source: ts43.Endpoint{Channel: transferTestChannel{}, Device: ts43.Device{IMEI: "111111111111111"}},
				Target: ts43.Endpoint{Device: ts43.Device{IMEI: "222222222222222", EID: "89049032000001000000000000000000"}},
			})
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			reader := bufio.NewReader(strings.NewReader(tt.input))
			ctx := t.Context()
			err = runTransfer(ctx, reader, io.Discard, client, transferReaders{sourceLPA: func(got context.Context) (*lpa.Client, error) {
				if got != ctx {
					t.Error("source LPA factory lost the transfer context")
				}
				return nil, sourceLPAErr
			}})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("runTransfer() error = %v, want %v", err, tt.wantErr)
			}
			if err.Error() != tt.wantErr.Error() {
				t.Errorf("runTransfer() error = %q, want %q", err, tt.wantErr)
			}
			if !slices.Equal(calls, tt.wantCalls) {
				t.Errorf("HTTP operations = %v, want %v", calls, tt.wantCalls)
			}
		})
	}
}

func TestSelectSMDSProfile(t *testing.T) {
	entries := []sgp22.EventEntry{
		{EventID: "first", Address: "first.example"},
		{EventID: "second", Address: "second.example"},
	}
	for _, tt := range []struct {
		name    string
		entries []sgp22.EventEntry
		input   string
		want    sgp22.EventEntry
	}{
		{"single entry", entries[:1], "", entries[0]},
		{"choose second entry", entries, "3\n2\n", entries[1]},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := selectSMDSProfile(t.Context(), bufio.NewReader(strings.NewReader(tt.input)), io.Discard, tt.entries)
			if err != nil || got.EventID != tt.want.EventID || got.Address != tt.want.Address {
				t.Fatalf("selected event = %+v, want %+v, err = %v", got, tt.want, err)
			}
		})
	}
}

type smdsTestProcessor func(context.Context, sgp22.EventEntry, *lpa.DownloadOptions) (*lpa.ProfileResult, error)

func (process smdsTestProcessor) ProcessEvent(ctx context.Context, entry sgp22.EventEntry, opts *lpa.DownloadOptions) (*lpa.ProfileResult, error) {
	return process(ctx, entry, opts)
}

func TestProcessSMDSEvent(t *testing.T) {
	first := sgp22.EventEntry{Address: "alternate.example", EventID: "discovery"}
	selected := sgp22.EventEntry{Address: "dp.example", EventID: "download", SourceOID: "1.2.3", EventType: sgp22.EventDownload}
	opts := &lpa.DownloadOptions{Device: lpa.DeviceInfo{IMEI: "222222222222222"}}
	receipt := &lpa.ProfileResult{Installed: true, Installation: &sgp22.LoadBoundProfilePackageResponse{}}
	for _, tt := range []struct {
		name string
		err  error
	}{
		{"cascaded download", nil},
		{"receipt with pending notification", &lpa.OperationError{Notification: errors.New("delivery unavailable")}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			var calls []sgp22.EventEntry
			process := smdsTestProcessor(func(gotCtx context.Context, entry sgp22.EventEntry, gotOpts *lpa.DownloadOptions) (*lpa.ProfileResult, error) {
				if gotCtx != ctx || gotOpts != opts {
					t.Fatal("discovery lost the download context or options")
				}
				calls = append(calls, entry)
				if len(calls) == 1 {
					return &lpa.ProfileResult{Events: []sgp22.EventEntry{{Address: "unused.example", EventID: "unused"}, selected}}, nil
				}
				return receipt, tt.err
			})
			got, err := processSMDSEvent(ctx, bufio.NewReader(strings.NewReader("2\n")), io.Discard, process, first, opts)
			if got != receipt || err != tt.err || !reflect.DeepEqual(calls, []sgp22.EventEntry{first, selected}) {
				t.Fatalf("processed events = %+v, result = %v, error = %v", calls, got, err)
			}
		})
	}
	t.Run("discovery cycle", func(t *testing.T) {
		var calls int
		process := smdsTestProcessor(func(context.Context, sgp22.EventEntry, *lpa.DownloadOptions) (*lpa.ProfileResult, error) {
			calls++
			if calls > 1 {
				t.Fatal("contacted a repeated event")
			}
			again := first
			again.Address = strings.ToUpper(first.Address)
			return &lpa.ProfileResult{Events: []sgp22.EventEntry{again}}, nil
		})
		if _, err := processSMDSEvent(t.Context(), nil, io.Discard, process, first, opts); err == nil || calls != 1 {
			t.Fatalf("calls = %d, error = %v", calls, err)
		}
	})
	t.Run("canceled before the next selection", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		process := smdsTestProcessor(func(context.Context, sgp22.EventEntry, *lpa.DownloadOptions) (*lpa.ProfileResult, error) {
			cancel()
			return &lpa.ProfileResult{Events: []sgp22.EventEntry{first, selected}}, nil
		})
		var output strings.Builder
		_, err := processSMDSEvent(ctx, bufio.NewReader(strings.NewReader("")), &output, process, first, opts)
		if !errors.Is(err, context.Canceled) || output.Len() != 0 {
			t.Fatalf("output = %q, error = %v", output.String(), err)
		}
	})
}

type transferTestDoer func(*http.Request) (*http.Response, error)

func TestRunTransferRetriesFromPendingResult(t *testing.T) {
	var operations []ts43.Operation
	client, err := ts43.New(&ts43.Config{
		Entitlement: ts43.Entitlement{Server: "https://carrier.example"},
		Source:      ts43.Endpoint{Channel: transferTestChannel{}, Device: ts43.Device{IMEI: "111111111111111"}},
		Target:      ts43.Endpoint{Device: ts43.Device{IMEI: "222222222222222", EID: "test-target"}},
		HTTPClient: transferTestDoer(func(req *http.Request) (*http.Response, error) {
			op := ts43.Operation(req.URL.Query().Get("operation"))
			operations = append(operations, op)
			var body string
			switch op {
			case "":
				body = `{"TOKEN":{"token":"source"}}`
			case ts43.OperationCheck:
				body = `{"ap2009":{"OperationResult":1,"PrimaryAppEligibility":1}}`
			case ts43.OperationManage:
				body = `{"ap2009":{"OperationResult":1,"SubscriptionResult":4}}`
			case ts43.OperationAcquireConf:
				if len(operations) == 4 {
					return nil, context.DeadlineExceeded
				}
				body = `{"ap2009":{"OperationResult":1,"PrimaryConfiguration":{"ServiceStatus":4}}}`
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	err = runTransfer(t.Context(), bufio.NewReader(strings.NewReader("y\n")), io.Discard, client, transferReaders{})
	var denied *ts43.CarrierDeniedError
	want := []ts43.Operation{"", ts43.OperationCheck, ts43.OperationManage, ts43.OperationAcquireConf, ts43.OperationAcquireConf}
	if !errors.As(err, &denied) || !slices.Equal(operations, want) {
		t.Fatalf("requests = %v, err = %v", operations, err)
	}
}

type readerTestSIM struct {
	transferTestChannel
	identity ts43.Identity
	closed   bool
}

func (r *readerTestSIM) Identity(context.Context) (*ts43.Identity, error) {
	if r.closed {
		return nil, errors.New("reader closed")
	}
	return &r.identity, nil
}

func (r *readerTestSIM) Close() error {
	if r.closed {
		return errors.New("reader closed twice")
	}
	r.closed = true
	return nil
}

func TestInstalledProfileUsesTargetReaderAfterTokenRejection(t *testing.T) {
	for _, reject := range []int{http.StatusUnauthorized, http.StatusNetworkAuthenticationRequired} {
		t.Run(fmt.Sprint(reject), func(t *testing.T) {
			sourceSIM := &readerTestSIM{identity: ts43.Identity{MCC: "001", MNC: "01", IMSI: "001010000000001", GID1: "01"}}
			targetSIM := &readerTestSIM{identity: ts43.Identity{MCC: "001", MNC: "02", IMSI: "001020000000001", ICCID: "installed", GID1: "02"}}
			oldProfile := &readerTestSIM{identity: ts43.Identity{ICCID: "previous-profile"}}
			source := &readerChannel{card: sourceSIM}
			released, opens := false, 0
			target := &readerChannel{
				releaseLPA: func() error {
					if released {
						t.Fatal("LPA released twice")
					}
					released = true
					return nil
				},
				open: func(context.Context) (simConnection, error) {
					if !released || !sourceSIM.closed {
						t.Fatal("opened target SIM before readers were released")
					}
					opens++
					if opens == 1 {
						return oldProfile, nil
					}
					return targetSIM, nil
				},
			}
			updates, queries := 0, 0
			client, err := ts43.New(&ts43.Config{
				Entitlement: ts43.Entitlement{Server: "https://carrier.example", TransferType: ts43.TransferTypeTemporaryToken, Version: "14.0"},
				Now:         func() time.Time { return time.Unix(0, 0) },
				Source:      ts43.Endpoint{Channel: source, Device: ts43.Device{IMEI: "111111111111111"}},
				Target:      ts43.Endpoint{Channel: target, Device: ts43.Device{IMEI: "222222222222222", EID: "target"}},
				HTTPClient: transferTestDoer(func(req *http.Request) (*http.Response, error) {
					fields := req.URL.Query()
					var body string
					code := http.StatusOK
					switch ts43.Operation(fields.Get("operation")) {
					case "":
						want := sourceSIM.identity.GID1
						if updates > 0 {
							want = targetSIM.identity.GID1
						}
						if fields.Get("GID1") != want {
							t.Fatalf("authentication GID1 = %q, want %q", fields.Get("GID1"), want)
						}
						body = `{"TOKEN":{"token":"auth","Validity":3600}}`
					case ts43.OperationCheck:
						body = `{"ap2009":{"OperationResult":1,"PrimaryAppEligibility":1}}`
					case ts43.OperationTempToken:
						body = fmt.Sprintf(`{"ap2009":{"OperationResult":1,"TemporaryToken":%q,"TemporaryTokenExpiry":"2030-01-01T00:00:00Z","OperationTargets":"ManageSubscription,AcquireConfiguration"}}`, fields.Get("GID1"))
					case ts43.OperationManage:
						if fields.Get("operation_type") == ts43.OperationTypeTransferSubscription.String() {
							body = `{"ap2009":{"OperationResult":1,"SubscriptionResult":4}}`
							break
						}
						updates++
						if updates == 1 {
							code = reject
							break
						}
						if fields.Get("temporary_token") != "02" || fields.Get("terminal_iccid") != "installed" {
							t.Fatal("update lost target credential or ICCID")
						}
						body = `{"ap2009":{"OperationResult":1,"SubscriptionResult":3}}`
					case ts43.OperationAcquireConf:
						queries++
						if queries == 1 {
							body = `{"ap2009":{"OperationResult":1,"PrimaryConfiguration":{"ServiceStatus":3,"DownloadInfo":{"ProfileSmdpAddress":"smdp.example","ProfileIccid":"installed"}}}}`
							break
						}
						body = `{"ap2009":{"PrimaryConfiguration":{"ServiceStatus":1}}}`
					}
					return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			result, err := client.Transfer(t.Context())
			if err != nil || result.State != ts43.StatePendingDownload || released {
				t.Fatalf("download = %+v, released = %t, err = %v", result, released, err)
			}
			if err := source.Close(); err != nil {
				t.Fatal(err)
			}
			result, err = client.CompleteActivation(t.Context(), result, ts43.ActivationResult{ICCID: "installed"})
			if !errors.Is(err, ts43.ErrSIMChanged) || result.State != ts43.StatePendingActivation || updates != 1 {
				t.Fatalf("previous target profile: state=%v updates=%d err=%v", result.State, updates, err)
			}
			result, err = (transferReaders{targetSIM: target}).retry(t.Context(), client, result, err)
			if err != nil || result.State != ts43.StateDone || updates != 2 || queries != 2 || opens != 2 || !oldProfile.closed {
				t.Fatalf("state=%v updates=%d queries=%d opens=%d err=%v", result.State, updates, queries, opens, err)
			}
			if err := target.Close(); err != nil || !targetSIM.closed {
				t.Fatalf("close target: %v", err)
			}
		})
	}
}

func (f transferTestDoer) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}

type transferTestChannel struct{}

func (transferTestChannel) Identity(context.Context) (*ts43.Identity, error) {
	return &ts43.Identity{ICCID: "8910000000000000000", IMSI: "310260123456789", MCC: "310", MNC: "260"}, nil
}

func (transferTestChannel) AuthenticateAKA(context.Context, *ts43.AKARequest) (*ts43.AKAResponse, error) {
	return nil, errors.New("unexpected AKA challenge")
}
