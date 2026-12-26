module github.com/garamsh/mica/e2e

go 1.26.0

require (
	github.com/garamsh/mica/lib/runtimeapi v0.0.0
	github.com/garamsh/sluice/egressapi v0.1.0-dev.7.0.20261226140552-5c0d7f90f523
	github.com/stretchr/testify v1.12.1
	golang.org/x/sys v0.51.0
	google.golang.org/grpc v1.86.0
	google.golang.org/protobuf v1.36.12
)

require (
	github.com/garamsh/sluice/sealed v0.1.0-dev.7.0.20261226140552-5c0d7f90f523 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/net v0.65.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261208174415-ec42e8b014cb // indirect
)

replace github.com/garamsh/mica/lib/runtimeapi => ../lib/runtimeapi
