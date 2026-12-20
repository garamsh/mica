package v1alpha2

// ClientConnectionMark is the socket mark (SO_MARK) that admits a client's own
// TCP connection from the node to a Machine ahead of the Machine's ingress
// policy, so a client that forwards a port of a Machine to it reaches the port
// whatever the policy admits. A packet whose mark holds every bit of it, TCP,
// leaving by one of the node's taps, is accepted. Setting a mark takes
// CAP_NET_ADMIN, which the node's other processes do not hold.
const ClientConnectionMark uint32 = 0x2000
