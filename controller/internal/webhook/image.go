package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/garamsh/mica/controller/internal/imagecheck"
	"github.com/garamsh/mica/controller/internal/podcheck"
)

// The paths of the image webhooks: the mutating one that pins a verified tag to its digest and
// records the SBOM, and the validating one that refuses what the TrustPolicy refuses. They are two
// so that the refusal judges the Pod after every mutating webhook has changed it.
const (
	ImagePinPath = "/mutate-pod-image"
	ImagePath    = "/validate-pod-image"
)

// AnnotationSBOM is the Pod annotation holding, as a JSON object, the SBOM reference of each
// container whose image has one, by container name, and of each image volume's, by "volumes/" and
// the volume's name, which no container's name is; it is empty when none has.
const AnnotationSBOM = "mica.garam.sh/sbom"

// NewImagePinHandler returns the mutating handler that, for a created or updated Pod of one of
// classes' RuntimeClasses, replaces each new image a trusted signer signed by the image with its
// digest, and writes AnnotationSBOM. It never refuses: an image it cannot check is left as it is,
// for the validating handler to judge.
func NewImagePinHandler(classes podcheck.Checker, images imagecheck.Checker, decoder admission.Decoder) admission.Handler {
	return &imagePinHandler{images: imageHandler{classes: classes, images: images, decoder: decoder}}
}

// NewImageHandler returns the validating handler that refuses a created or updated Pod of one of
// classes' RuntimeClasses when the TrustPolicy requires a signature and a new image is not pinned
// to a digest a trusted signer signed, or could not be checked. Without the requirement it allows
// the Pod and warns of each image not verified.
func NewImageHandler(classes podcheck.Checker, images imagecheck.Checker, decoder admission.Decoder) admission.Handler {
	return &imageHandler{classes: classes, images: images, decoder: decoder}
}

type imageHandler struct {
	classes podcheck.Checker
	images  imagecheck.Checker
	decoder admission.Decoder
}

// sbomKey is the key AnnotationSBOM holds an image under.
func sbomKey(img imagecheck.Image) string {
	if img.Volume != "" {
		return volumeKey(img.Volume)
	}
	return img.Container
}

func volumeKey(name string) string { return "volumes/" + name }

// imageField is one image of a Pod being admitted, with the way to change it.
type imageField struct {
	image imagecheck.Image
	set   func(string)
}

// decode reads the Pod and, for an update, the Pod before it. ok is false when the request is not
// one the image webhooks judge.
func (h *imageHandler) decode(req admission.Request) (pod, old *corev1.Pod, ok bool, err error) {
	if req.Operation != admissionv1.Create && req.Operation != admissionv1.Update {
		return nil, nil, false, nil
	}
	pod = &corev1.Pod{}
	if err := h.decoder.Decode(req, pod); err != nil {
		return nil, nil, false, fmt.Errorf("decode pod: %w", err)
	}
	if !h.classes.Applies(pod.Spec) {
		return nil, nil, false, nil
	}
	if req.Operation == admissionv1.Update {
		old = &corev1.Pod{}
		if err := h.decoder.DecodeRaw(req.OldObject, old); err != nil {
			return nil, nil, false, fmt.Errorf("decode the old pod: %w", err)
		}
	}
	return pod, old, true, nil
}

// newImages is the images of pod that old did not hold in the same container or image volume:
// every image of a created Pod, and on an update only those changed, since a running Pod's image
// was judged when it came. Kubernetes lets no update change a Pod's volumes.
func newImages(pod, old *corev1.Pod) []imageField {
	before := map[string]string{}
	if old != nil {
		for _, c := range old.Spec.Containers {
			before[c.Name] = c.Image
		}
		for _, c := range old.Spec.InitContainers {
			before[c.Name] = c.Image
		}
		for _, c := range old.Spec.EphemeralContainers {
			before[c.Name] = c.Image
		}
		for _, v := range old.Spec.Volumes {
			if v.Image != nil {
				before[volumeKey(v.Name)] = v.Image.Reference
			}
		}
	}
	var out []imageField
	put := func(img imagecheck.Image, image *string) {
		if prev, ok := before[sbomKey(img)]; ok && prev == *image {
			return
		}
		img.Name = *image
		out = append(out, imageField{image: img, set: func(v string) { *image = v }})
	}
	add := func(path, name string, image *string) {
		put(imagecheck.Image{Path: path, Container: name}, image)
	}
	for i := range pod.Spec.Containers {
		c := &pod.Spec.Containers[i]
		add(fmt.Sprintf("spec.containers[%d].image", i), c.Name, &c.Image)
	}
	for i := range pod.Spec.InitContainers {
		c := &pod.Spec.InitContainers[i]
		add(fmt.Sprintf("spec.initContainers[%d].image", i), c.Name, &c.Image)
	}
	for i := range pod.Spec.EphemeralContainers {
		c := &pod.Spec.EphemeralContainers[i]
		add(fmt.Sprintf("spec.ephemeralContainers[%d].image", i), c.Name, &c.Image)
	}
	for i := range pod.Spec.Volumes {
		v := &pod.Spec.Volumes[i]
		if v.Image != nil {
			put(imagecheck.Image{Path: fmt.Sprintf("spec.volumes[%d].image.reference", i), Volume: v.Name}, &v.Image.Reference)
		}
	}
	return out
}

func imagesOf(fields []imageField) []imagecheck.Image {
	out := make([]imagecheck.Image, len(fields))
	for i, f := range fields {
		out[i] = f.image
	}
	return out
}

func pullSecretNames(pod *corev1.Pod) []string {
	names := make([]string, 0, len(pod.Spec.ImagePullSecrets))
	for _, s := range pod.Spec.ImagePullSecrets {
		names = append(names, s.Name)
	}
	return names
}

func (h *imageHandler) Handle(ctx context.Context, req admission.Request) admission.Response {
	pod, old, ok, err := h.decode(req)
	if err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if !ok {
		return admission.Allowed("")
	}
	report, err := h.images.Check(ctx, req.Namespace, pullSecretNames(pod), imagesOf(newImages(pod, old)))
	if err != nil {
		return admission.Errored(http.StatusServiceUnavailable, err)
	}
	if refusals := report.Refusals(); len(refusals) > 0 {
		return admission.Denied(strings.Join(refusals, "; "))
	}
	return admission.Allowed("").WithWarnings(report.Warnings()...)
}

type imagePinHandler struct {
	images imageHandler
}

func (h *imagePinHandler) Handle(ctx context.Context, req admission.Request) admission.Response {
	pod, old, ok, err := h.images.decode(req)
	if err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if !ok {
		return admission.Allowed("")
	}
	fields := newImages(pod, old)
	report, err := h.images.images.Check(ctx, req.Namespace, pullSecretNames(pod), imagesOf(fields))
	if err != nil {
		// Whether a signature is required is unknown; the validating handler refuses the Pod.
		return admission.Allowed("the TrustPolicy could not be read; no image was pinned")
	}
	sboms := previousSBOMs(pod, old)
	for i, res := range report.Results {
		if pinned := res.Pinned(); pinned != "" {
			fields[i].set(pinned)
		}
		key := sbomKey(res.Image)
		delete(sboms, key)
		if res.Artifact.SBOM != "" {
			sboms[key] = res.Artifact.SBOM
		}
	}
	value := ""
	if len(sboms) > 0 {
		raw, err := json.Marshal(sboms)
		if err != nil {
			return admission.Errored(http.StatusInternalServerError, fmt.Errorf("encode the SBOM annotation: %w", err))
		}
		value = string(raw)
	}
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[AnnotationSBOM] = value
	mutated, err := json.Marshal(pod)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, fmt.Errorf("encode pod: %w", err))
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, mutated)
}

// previousSBOMs is the SBOM references an updated Pod held for the images it still holds, read
// from the old Pod so that an update cannot write one of its own; a created Pod holds none.
func previousSBOMs(pod, old *corev1.Pod) map[string]string {
	out := map[string]string{}
	if old == nil {
		return out
	}
	var held map[string]string
	if err := json.Unmarshal([]byte(old.Annotations[AnnotationSBOM]), &held); err != nil {
		return out
	}
	names := map[string]bool{}
	for _, c := range pod.Spec.Containers {
		names[c.Name] = true
	}
	for _, c := range pod.Spec.InitContainers {
		names[c.Name] = true
	}
	for _, c := range pod.Spec.EphemeralContainers {
		names[c.Name] = true
	}
	for _, v := range pod.Spec.Volumes {
		if v.Image != nil {
			names[volumeKey(v.Name)] = true
		}
	}
	for name, ref := range held {
		if names[name] {
			out[name] = ref
		}
	}
	return out
}
