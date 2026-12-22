package v1alpha2

// Release is the release of v1alpha2 this package encodes, which a node built
// from it reports in GetRuntimeInfoResponse.release (runtime-api.md, Scope and
// version). Each addition to the version raises it by one.
const Release uint32 = 15
