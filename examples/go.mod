module github.com/damonto/ts43-go/examples

go 1.26.3

require github.com/damonto/euicc-go v1.2.1-0.20270101164250-2a9a301a72dc

replace github.com/damonto/ts43-go => ..

require (
	github.com/damonto/ts43-go v0.0.0
	github.com/damonto/wwan-go v0.2.1-0.20270101162840-19a87a8e900e
)

require (
	github.com/ebitengine/purego v0.11.3 // indirect
	github.com/telesma-app/pcsc v0.10.2 // indirect
	golang.org/x/sys v0.51.0 // indirect
)
