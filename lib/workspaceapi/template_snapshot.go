package workspaceapi

// AnnotationTemplateSnapshot, on a SandboxTemplate (extensions.agents.x-k8s.io), set to "true",
// has the node agent of each node boot the template once, snapshot it when its guest is ready and
// restore every new Sandbox of the template from that snapshot with a new identity; a warm pool's
// Sandboxes wait at the node-disk depth and are restored when claimed (ADR 0118 item 2,
// ADR 0172). Any other value, or none, boots each Sandbox.
const AnnotationTemplateSnapshot = "sandbox.garam.sh/template-snapshot"

// AnnotationPrebake, on a SandboxTemplate, lists the combinations of its plugins the node agent
// snapshots ahead, beside the template's own boot: a JSON array of combinations, each a JSON array
// of names of entries of the template's sandbox.garam.sh/plugins, such as [["docker"],["docker",
// "display"]]. Only a combination's plugins that start services are baked into its snapshot; the
// others are attached after a restore (ADR 0122 item 7, ADR 0184).
const AnnotationPrebake = "sandbox.garam.sh/prebake"
