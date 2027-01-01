module github.com/garamsh/mica/e2e

go 1.26.0

require (
	github.com/garamsh/mica/lib/runtimeapi v0.0.0
	github.com/garamsh/sluice/egressapi v0.1.0-dev.17.0.20270101132117-431c4426aafa
	github.com/stretchr/testify v1.12.1
	golang.org/x/sys v0.51.0
	google.golang.org/grpc v1.86.0
	google.golang.org/protobuf v1.36.12
)

require github.com/jfreymuth/pulse v0.1.3

require github.com/garamsh/sluice/tokenapi v0.1.0-dev.17

require (
	github.com/coder/websocket v1.8.17 // indirect
	github.com/jezek/xgb v1.3.1
)

require (
	github.com/garamsh/mica/lib/computerapi v0.0.0-00010101000000-000000000000
	github.com/garamsh/mica/lib/plugin v0.0.0
	github.com/garamsh/sluice/sealed v0.1.0-dev.17 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/net v0.65.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261221170044-6871568f69e5 // indirect
)

replace github.com/garamsh/mica/lib/runtimeapi => ../lib/runtimeapi

replace github.com/garamsh/mica/lib/computerapi => ../lib/computerapi

replace github.com/garamsh/mica/lib/plugin => ../lib/plugin
