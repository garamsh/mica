package workspaceapi

// AnnotationEngineInside, "true" on a Sandbox, says that its computer has an agent engine in it, which a
// person may have signed in to, so that no copy is made of it (ADR 0256). Whoever makes the Sandbox gives
// it for an engine in the image, and the node agent before it merges a plugin that is one. It is never
// taken off, since what was signed in to stays in the VM.
const AnnotationEngineInside = "sandbox.garam.sh/engine-inside"

// EngineInside answers whether a Sandbox of these annotations has an engine in it.
func EngineInside(annotations map[string]string) bool {
	return annotations[AnnotationEngineInside] == "true"
}
