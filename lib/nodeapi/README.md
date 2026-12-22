# nodeapi

The node API's contract: the calls the node agent serves beside the Kubernetes API (wake, pause, exec, files, the terminal and ports), the AuthZEN action each call is authorized as, and its RFC 9457 problems ([ADR 0125](../../docs/architecture/adr/0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md), [ADR 0155](../../docs/architecture/adr/0155-the-node-agent-runs-a-pods-one-container-as-its-vm-on-the-runtime-api-of-the-handlers-micad-keeps-its-records-in-a-file-and-serves-wake-pause-and-exec-at-the-node-api.md)).

- `nodeapi.go` holds the paths, the request and answer types and the action of each call. A call added later names its action here.
- `files.go` holds the file calls' guest path (`GuestPath`, parsed absolute and clean at the boundary), owner, patch, listing and search types; a file call names its path in the query and is authorized with it as the action's `path` property.
- `nodeapi.go` also holds `QueryContainer`, the query parameter exec, terminal, file and search calls name a container of the Pod in (the Pod's main container when absent), and the problem `container-not-found` (404) a name the Pod has not is answered with.
- `terminal.go` holds the terminal's lines both ways: its start, its input, resizes and the end of input, and its output and exit.
- `ports.go` holds the port calls' guest port (`ParsePort`, carried as the action's `port` property), the exposed port and listing types, and the preview URL template with its two placeholders, `{port}` and `{sandbox}` ([ADR 0166](../../docs/architecture/adr/0166-the-node-api-records-a-sandboxs-exposed-ports-in-an-annotation-answers-each-ports-url-from-the-nodeapi-sections-template-and-passes-http-and-websocket-to-it-as-the-action-sandbox-port-proxy-amending-adr-0125-items-6-and-7.md)).
- `problem.go` holds the problem document, its type URIs and the writer every handler answers an error with.
- The package imports nothing outside the standard library.
