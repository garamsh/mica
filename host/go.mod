module github.com/garamsh/mvmd/host

go 1.26.0

require (
	github.com/garamsh/mvmd/lib/atomicfile v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/nodeapi v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/runtimeapi v0.0.0
	github.com/garamsh/mvmd/lib/shimapi v0.0.0-00010101000000-000000000000
	github.com/prometheus/client_golang v1.25.0
	github.com/stretchr/testify v1.12.1
	google.golang.org/grpc v1.85.1
	google.golang.org/protobuf v1.36.12
)

require golang.org/x/crypto v0.60.0 // indirect

require (
	github.com/Microsoft/go-winio v0.6.4 // indirect
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/klauspost/compress v1.20.5 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/pkg/errors v0.9.1 // indirect
	github.com/prometheus/client_model v0.6.3 // indirect
	github.com/prometheus/common v0.72.0 // indirect
	github.com/prometheus/procfs v0.22.0 // indirect
)

require (
	github.com/garamsh/mvmd/lib/hostapi v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/identity v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/iso9660 v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/metrics v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/orchapi v0.0.0-00010101000000-000000000000
	go.yaml.in/yaml/v3 v3.0.5
	golang.org/x/net v0.64.0 // indirect
	golang.org/x/sys v0.50.0
	golang.org/x/text v0.44.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260928230214-8a89bd6388cc // indirect
)

replace github.com/garamsh/mvmd/lib/identity => ../lib/identity

replace github.com/garamsh/mvmd/lib/hostapi => ../lib/hostapi

replace github.com/garamsh/mvmd/lib/iso9660 => ../lib/iso9660

replace github.com/garamsh/mvmd/lib/orchapi => ../lib/orchapi

replace github.com/garamsh/mvmd/lib/metrics => ../lib/metrics

replace github.com/garamsh/mvmd/lib/init => ../lib/init

require (
	github.com/garamsh/mvmd/lib/init v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/machineapi v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/routeapi v0.0.0-00010101000000-000000000000
	github.com/garamsh/sluice/sealed v0.1.0-dev.2
	github.com/go-jose/go-jose/v4 v4.1.9
	github.com/spiffe/go-spiffe/v2 v2.11.0
	github.com/ti-mo/conntrack v0.6.0
	github.com/ti-mo/netfilter v0.5.3
	github.com/vishvananda/netlink v1.3.1
	golang.zx2c4.com/wireguard/wgctrl v0.0.0-20241231184526-a9ab2273dd10
)

require (
	github.com/garamsh/mvmd/lib/connlimit v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/wire v0.0.0-00010101000000-000000000000
	github.com/garamsh/sluice/egressapi v0.1.0-dev.2
	github.com/google/go-cmp v0.7.0 // indirect
	github.com/kylelemons/godebug v1.1.0 // indirect
	github.com/mdlayher/genetlink v1.3.2 // indirect
	github.com/mdlayher/netlink v1.11.2 // indirect
	github.com/mdlayher/socket v0.6.0 // indirect
	github.com/vishvananda/netns v0.0.5 // indirect
	go.yaml.in/yaml/v4 v4.0.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.zx2c4.com/wireguard v0.0.0-20231211153847-12269c276173 // indirect
)

replace github.com/garamsh/mvmd/lib/atomicfile => ../lib/atomicfile

replace github.com/garamsh/mvmd/lib/wire => ../lib/wire

replace github.com/garamsh/mvmd/lib/machineapi => ../lib/machineapi

replace github.com/garamsh/mvmd/lib/routeapi => ../lib/routeapi

replace github.com/garamsh/mvmd/lib/connlimit => ../lib/connlimit

replace github.com/garamsh/mvmd/lib/runtimeapi => ../lib/runtimeapi

replace github.com/garamsh/mvmd/lib/nodeapi => ../lib/nodeapi

replace github.com/garamsh/mvmd/lib/shimapi => ../lib/shimapi
