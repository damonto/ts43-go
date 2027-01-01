# ts43-go

A Go library for GSMA TS.43 eSIM transfers and Wi-Fi Calling entitlement. It supports transfers from a physical SIM or an eSIM to a target eSIM using Google carrier configurations.

## Installation

Requires **Go 1.26.3 or newer**.

```sh
go get github.com/damonto/ts43-go
```

The package name is `ts43`. [Go API reference](https://pkg.go.dev/github.com/damonto/ts43-go)

## Try an eSIM transfer

The [example CLI](examples) requires PC/SC, two CCID readers, a source SIM, and a target eUICC. Prepare a directory containing your `entitlement.json` carrier catalog and set `SOURCE_IMEI` and `TARGET_IMEI` to the two devices' IMEIs.

```sh
git clone https://github.com/damonto/ts43-go.git
cd ts43-go/examples
go run . \
  -carrier-config-dir /path/to/carrier-files \
  -source-imei "$SOURCE_IMEI" \
  -target-imei "$TARGET_IMEI"
```

The CLI prompts you to choose the readers. Add `-source-psim` for a physical source SIM. Run `go run . -h` for all options. If the carrier requires a web portal, use a browser or WebView with the [transfer portal bridge](examples/odsa_service_flow.js).

## Use the library

Supply a SIM connection through `ts43.NewSource` or your own `ts43.Channel`. If you use carrier catalogs, load your `entitlement.json` into `ts43.EntitlementConfigs` or `wfc.json` into `ts43.WFCConfigs` with `json.Unmarshal`.

- **eSIM transfer.** Start with `Client.Transfer` and handle the returned events. Use `Client.Continue` to resume the flow. Your application hosts any carrier prompts and installs the profile with a Local Profile Assistant (LPA), then reports the installed ICCID with `Client.CompleteActivation`. [Example transfer loop](examples/transfer.go)
- **Wi-Fi Calling.** Call `ts43.CheckWFCEntitlement` with the source subscription and its carrier settings. If the carrier requires a portal, pass its callback to `WFCResult.Continue`. [Portal bridge](examples/vowifi_service_flow.js)

## License

Licensed under the [GNU General Public License v3.0](LICENSE).
