# nodeapi

The node API's contract: the calls the node agent serves beside the Kubernetes API (wake, pause, exec), the AuthZEN action each call is authorized as, and its RFC 9457 problems ([ADR 0125](../../docs/architecture/adr/0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md), [ADR 0155](../../docs/architecture/adr/0155-the-node-agent-runs-a-pods-one-container-as-its-vm-on-the-runtime-api-of-the-handlers-mvmd-keeps-its-records-in-a-file-and-serves-wake-pause-and-exec-at-the-node-api.md)).

- `nodeapi.go` holds the paths, the request and answer types and the action of each call. A call added later names its action here.
- `problem.go` holds the problem document, its type URIs and the writer every handler answers an error with.
- The package imports nothing outside the standard library.
