package v1alpha2

// ClientConnectionMark is the socket mark (SO_MARK) that admits a client's own
// TCP connection from the node to a Machine ahead of the Machine's ingress
// policy, so a client that forwards a port of a Machine to it reaches the port
// whatever the policy admits. A packet whose mark holds every bit of it, TCP,
// leaving by one of the node's taps, is accepted.
//
// The mark is trusted as the node's processes are. Since Linux 5.17 setting it
// takes CAP_NET_RAW or CAP_NET_ADMIN in the node's network namespace, so a
// root process of a hostNetwork Pod, which holds CAP_NET_RAW by default, can
// set it too and reach any port of the node's Machines (ADR 0200).
const ClientConnectionMark uint32 = 0x2000
