module github.com/garamsh/mvmd/node

go 1.26.0

require (
	github.com/garamsh/mvmd/lib/atomicfile v0.0.0-00010101000000-000000000000 // indirect
	github.com/vishvananda/netlink v1.3.1 // indirect
	golang.org/x/sys v0.50.0 // indirect
)

require (
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/garamsh/mvmd/lib/hostapi v0.0.0-00010101000000-000000000000 // indirect
	github.com/garamsh/mvmd/lib/identity v0.0.0-00010101000000-000000000000 // indirect
	github.com/garamsh/mvmd/lib/machineapi v0.0.0-00010101000000-000000000000 // indirect
	github.com/garamsh/mvmd/lib/metrics v0.0.0-00010101000000-000000000000 // indirect
	github.com/garamsh/mvmd/lib/orchapi v0.0.0-00010101000000-000000000000 // indirect
	github.com/garamsh/mvmd/lib/routeapi v0.0.0-00010101000000-000000000000 // indirect
	github.com/garamsh/mvmd/lib/sealed v0.0.0-00010101000000-000000000000 // indirect
	github.com/garamsh/mvmd/lib/wire v0.0.0-00010101000000-000000000000 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/prometheus/client_golang v1.25.0 // indirect
	github.com/prometheus/client_model v0.6.3 // indirect
	github.com/prometheus/common v0.72.0 // indirect
	github.com/prometheus/procfs v0.22.0 // indirect
	github.com/vishvananda/netns v0.0.5 // indirect
	go.yaml.in/yaml/v4 v4.0.0 // indirect
	golang.org/x/crypto v0.60.0 // indirect
	golang.org/x/net v0.64.0 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)

replace (
	github.com/garamsh/mvmd/lib/hostapi => ../lib/hostapi
	github.com/garamsh/mvmd/lib/identity => ../lib/identity
	github.com/garamsh/mvmd/lib/init => ../lib/init
	github.com/garamsh/mvmd/lib/metrics => ../lib/metrics
	github.com/garamsh/mvmd/lib/orchapi => ../lib/orchapi
)

require github.com/garamsh/mvmd/lib/init v0.0.0-00010101000000-000000000000

replace github.com/garamsh/mvmd/lib/atomicfile => ../lib/atomicfile

replace github.com/garamsh/mvmd/lib/wire => ../lib/wire

replace github.com/garamsh/mvmd/lib/machineapi => ../lib/machineapi

replace github.com/garamsh/mvmd/lib/routeapi => ../lib/routeapi

replace github.com/garamsh/mvmd/lib/sealed => ../lib/sealed
