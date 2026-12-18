package workspaceapi

// AnnotationTemplateSnapshot, on a SandboxTemplate (extensions.agents.x-k8s.io), set to "true",
// has the node agent of each node boot the template once, snapshot it when its guest is ready and
// restore every new Sandbox of the template from that snapshot with a new identity; a warm pool's
// Sandboxes wait at the node-disk depth and are restored when claimed (ADR 0118 item 2,
// ADR 0172). Any other value, or none, boots each Sandbox.
const AnnotationTemplateSnapshot = "mvmd.garam.sh/template-snapshot"
