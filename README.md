# ts43-go

A Go library for GSMA TS.43 eSIM transfers and Wi-Fi Calling provisioning.

Supports pSIM-to-eSIM and eSIM-to-eSIM transfers with Google carrier configurations. Your application supplies the SIM connection, carrier configuration, user interface, and Local Profile Assistant (LPA).

## Installation

Requires **Go 1.26.3 or newer**.

```sh
go get github.com/damonto/ts43-go
```

The package name is `ts43`.

## Run the example

The [example CLI](examples) requires PC/SC, two distinct CCID readers, a source SIM, and a target eUICC.

```sh
git clone https://github.com/damonto/ts43-go.git
cd ts43-go/examples
go mod tidy
go run . -list-readers
```

Set `SOURCE_IMEI` and `TARGET_IMEI` to your devices' IMEIs, then run:

```sh
go run . \
  -carrier-config-dir /path/to/carrier-files \
  -source-reader "Source Reader" \
  -target-reader "Target Reader" \
  -source-imei "$SOURCE_IMEI" \
  -target-imei "$TARGET_IMEI"
```

The directory must contain `entitlement.json`. Add `-source-psim` for a physical source SIM. Use `-auto-retry-511=0` to disable automatic HTTP 511 retries, or `-h` to see all options.

With `-use-smds-delayed-download`, the CLI follows the selected SM-DS event through any additional discovery servers. It prompts when a server offers multiple events.

For carrier portals, provide a browser or WebView using the [JavaScript bridge](examples/odsa_service_flow.js).

## Carrier configuration

Your application supplies `entitlement.json` for eSIM transfers and `wfc.json` for Wi-Fi Calling. Load them with `json.Unmarshal` into `ts43.EntitlementConfigs` or `ts43.WFCConfigs`.

## Use the library

Create a source channel with `ts43.NewSource` from a [`wwan-go`](https://github.com/damonto/wwan-go) SIM card, or implement `ts43.Channel` for your backend.

This example uses a loaded `catalog` (`*ts43.EntitlementConfigs`), a connected `sourceChannel` and a `targetChannel` that can open the activated profile after installation.

```go
client, err := ts43.New(&ts43.Config{
	Entitlements: catalog,
	Source: ts43.Endpoint{
		Channel: sourceChannel,
		Device:  ts43.Device{IMEI: sourceIMEI},
	},
	Target: ts43.Endpoint{
		Channel: targetChannel,
		Device:  ts43.Device{IMEI: targetIMEI, EID: targetEID},
	},
})
if err != nil {
	return err
}
defer client.CloseIdleConnections()

result, err := client.Transfer(ctx)
```

Set `Entitlement.SourceSIMType` to `ts43.SIMTypePSIM` for a physical source SIM. The default is eSIM. With catalog discovery, each `Transfer` selects the carrier for the current source SIM and binds it to the returned result. If you supply `Source.Device.ICCID` and the SIM reports a different ICCID, `Transfer` returns `ErrSIMChanged` before contacting the carrier. A channel that omits the ICCID uses the configured value.

For TS.43 14.0 and later, `Device.IMEIs` supplies the target IMEI list when sharing is enabled. Set `Entitlement.DisableMultiIMEISharing` to override the Pixel default.

Handle `result.Event`, resume with `client.Continue`, and call `client.CompleteActivation` with the installed ICCID after the LPA finishes. `Target.Channel` is needed only when carrier activation requires fresh target credentials. Keep a non-nil result returned with a polling error. `StatePendingConfiguration` resumes download preparation and `StatePendingActivation` resumes activation. After the carrier accepts the installation update, continuation only checks configuration. A result lives in memory for the lifetime of the process. Serialize calls on each result. [Example transfer loop](examples/transfer.go)

An application that receives FCM notifications can supply `Config.TransferNotificationToken` for the target device. Carriers with `EnableDelayedESIMPushNotification` receive it during transfer and pre-installation configuration checks. The application owns token acquisition and notification delivery.

## Wi-Fi Calling

`CheckWFCEntitlement` needs only the source subscription. After the carrier portal returns, call `result.Continue(ctx, callback)` on the successful `WFCResult`. Cancellation preserves the previous status. Portal completion rechecks entitlement with the original transport. An optional `WFCEntitlementRequest.NotificationToken` carries this subscription's FCM token.

`WFCConfig.RequestMode` defaults to `ts43.WFCRequestAuto`. A default single-app query uses the Pixel WFCActivation GET and expects a JSON EAP challenge on first authentication and an XML entitlement document on completion. Custom app or client settings, POST, and multi-app IMS provisioning select the carrier request. Use `ts43.WFCRequestActivation` to select the dedicated GET explicitly or `ts43.WFCRequestCarrier` for carrier-configured requests and XML or JSON entitlement responses.

[Wi-Fi Calling API](wfc.go) · [Portal bridge](examples/vowifi_service_flow.js)

## Development

Run these commands from the repository root and separately from `examples`:

```sh
go test -mod=readonly ./...
go vet -mod=readonly ./...
```

## License

Licensed under the [GNU General Public License v3.0](LICENSE).
