package app

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// network.gateway.tcp_port is the listener the adapter sends a Machine's other TCP to (ADR
// 0231): a value that did not reach it would leave that TCP to the Machine's policy.
func TestConfig_GivesTheNetworkTheGatewaysTCPListener(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{"socket":{"path":"/s","mode":"0660"},"state_dir":"/v","driver":"memory","vmm_uid_range":{"first":1000,"count":10},` +
		`"network":{"ipv4_prefix":"10.77.0.0/24","ipv4_gateway":"10.77.0.1","gateway":{"address":"10.77.0.1","http_port":8080,"tls_port":8443,"dns_port":5353,"tcp_port":3181}}}`))
	require.NoError(t, err)
	out, err := cfg.Network.toHostnet(cfg.VMMUIDRange)
	require.NoError(t, err)
	assert.Equal(t, uint16(3181), out.Gateway.TCPPort)
}
