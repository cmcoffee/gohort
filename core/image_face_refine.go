// Pass B of a two-pass edit: spend real steps on the face, and only on the face.
//
// The problem this solves is arithmetic, not prompting. An edit model works in
// latent space at roughly 1MP with an 8x downsample, so a face occupying 120px
// of a 1024px frame is about fifteen latent pixels — there is not enough signal
// there to reconstruct a specific person, and no amount of instruction adds
// any. Turning the step count up on the whole frame does not fix it either: it
// spends the entire budget re-rendering a beach to recover a nose.
//
// So: let pass A redraw the scene cheaply and approximately (that is what a
// "put them somewhere they have never been" request actually wants), then find
// the face IN THE RESULT, crop it, blow it up to the model's native working
// size, and re-render just that at a high step count with the original photo
// alongside it as the identity reference. A few hundred pixels of face instead
// of fifteen, at a fraction of the cost of a high-step full frame.
//
// Why crop-and-stitch rather than the mask input the connector already has
// (ComfyNodeMap.MaskNodes): a mask needs a graph wired for inpainting and an
// admin who mapped the node, and it still renders the face at whatever size it
// occupies in the frame. Cropping is arithmetic — it works on every editing
// backend, including the plain REST ones that have no graph at all, and it is
// the part that actually buys the resolution.
//
// This is best-effort by construction. Every failure path returns pass A's
// render untouched, because a scene that is right with a soft face beats an
// error where a picture should be. Each bail leaves a Debug breadcrumb: a
// silent no-op here looks exactly like a feature that was never switched on.
package core

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"path"
	"sort"
	"strings"

	"github.com/cmcoffee/gohort/core/media"
	xdraw "golang.org/x/image/draw"
)

const (
	// faceCropMargin grows the detector's square before cropping. The cascade
	// boxes the face proper — brow to chin — and re-rendering exactly that
	// leaves the model no jaw, hair or neck to blend against, which reads as a
	// mask edge no feather can hide.
	faceCropMargin = 1.7

	// faceWorkPixels is the long edge the crop is scaled to before it goes back
	// to the model: the working size these models are trained at. Below it the
	// exercise is pointless; far above it the model starts inventing detail it
	// was never trained to place.
	faceWorkPixels = 1024

	// faceFeatherFraction sets the blend band as a fraction of the crop's edge.
	faceFeatherFraction = 12

	// maxFaceRefines caps how many faces get their own render. Each one is a
	// full backend round trip, and a group shot would otherwise turn a single
	// edit into a dozen renders against a shared GPU. Faces are ordered
	// largest-first, so the cap keeps the subject and drops the crowd.
	maxFaceRefines = 2

	// faceRefinePrompt instructs the identity transfer.
	//
	// It names what must NOT change first. Given only "make this look like the
	// reference", the model re-poses the head to match the reference photo and
	// the refined crop no longer lines up with the body pass A drew — a
	// straight-on face stitched onto a three-quarter shoulder. The scene owns
	// the geometry and the light; the reference owns the identity, and nothing
	// else.
	//
	// It also says, in as many words, that the output is image 1 and never the
	// reference. "Make the person in the first image be the same person as in
	// the other image(s)" is a sentence an edit model can satisfy by handing
	// back the other image, and it does: the refinement then comes back as a
	// full copy of the reference photo, which the stitch dutifully shrinks into
	// a square where a face used to be. framesHold below refuses that render;
	// this paragraph is the half that tries not to provoke it.
	faceRefinePrompt = "Image 1 is the picture being edited. Every other image is a reference photograph of a person, supplied ONLY so you can see what that person's face looks like: do not copy their pose, their background, their framing or their crop, and do not output the reference image. " +
		"Output image 1, changed in exactly one respect: the face of the person in image 1 becomes the face of the person in the reference photograph, matching their facial structure, features and likeness. " +
		"Keep everything else in image 1 identical: the head angle, the gaze direction, the expression, the lighting, the shadows, the skin tone, the image grain, the hair, the clothing, the background and the framing."
)

// faceRefinePromptQwen is faceRefinePrompt in the words Qwen-Image-Edit was
// trained on. Its encoder labels the inputs Picture 1, Picture 2 itself, and
// handed the long "Image 1 ... every other image" paragraph it answered by
// returning the reference photo, every time but one in a night of face swaps.
const faceRefinePromptQwen = "Replace the face of the person in Picture 1 with the face of the person in Picture 2. " +
	"Keep Picture 1's head angle, gaze, expression, lighting, skin tone, hair, clothing, background and framing unchanged. " +
	"The output is Picture 1 with only the face changed."

func init() {
	RegisterTunable(TunableSpec{
		Key: "tune_image_face_steps", Category: "Images",
		Label:  "Face refinement steps",
		Help:   "Sampling steps for the second, face-only pass of an edit. Deliberately higher than the default.",
		Detail: "The first pass redraws the whole scene and is tuned for speed. This one runs on a small crop where identity is decided, so the steps are cheap and the detail is the entire point.",
		Kind:   KindInt, Default: 20, Min: 1, Max: 150,
	})
}

// faceRefine carries one refinement pass. A struct rather than a parameter list
// because every stage below needs the backend, the session and the identity
// references, and threading five arguments through four functions is how they
// drift apart.
type faceRefine struct {
	spec    RestImageSpec
	sess    *ToolSession
	backend string
	refs    []inputImage // the caller's ORIGINAL source photos: the identity
	seed    int
}

// refineFaces runs pass B over an edit's output when the request asked for it.
//
// It never returns an error: the caller has a finished picture in hand, and the
// worst outcome available here is "the face is no better than it already was".
func (s RestImageSpec) refineFaces(sess *ToolSession, req EditImageRequest, images []inputImage, out restImageOutcome, seed int) restImageOutcome {
	if !req.RefineFaces {
		return out
	}
	return faceRefine{spec: s, sess: sess, backend: req.Backend, refs: images, seed: seed}.run(out)
}

// run is the whole pass: decode, detect, and refine each face in turn.
func (f faceRefine) run(out restImageOutcome) restImageOutcome {
	// A URL-only backend hands back a link rather than pixels. Fetching it to
	// read those pixels is the same SSRF outcomeAsInputImage refuses by design,
	// and a face pass is not the place to make that exception.
	if out.b64 == "" {
		Debug("[face_refine] %q returns an image URL rather than image data: nothing to read, skipping", f.backend)
		return out
	}
	if len(f.refs) == 0 {
		Debug("[face_refine] no source photo on this edit: nothing to take an identity from, skipping")
		return out
	}
	// The crop occupies a slot, so a single-input backend has nowhere to put
	// the reference. Refining without one would sharpen whichever face pass A
	// invented, which is a better picture of the wrong person.
	if slots := f.spec.MaxImages(); slots < 2 {
		Debug("[face_refine] %q takes one image at a time: no slot for the identity reference alongside the crop, skipping", f.backend)
		return out
	}
	raw, err := base64.StdEncoding.DecodeString(out.b64)
	if err != nil {
		Debug("[face_refine] undecodable render: %v", err)
		return out
	}
	src, _, err := media.DecodeImage(raw)
	if err != nil {
		Debug("[face_refine] unreadable render: %v", err)
		return out
	}
	faces := detectFaces(src)
	if len(faces) == 0 {
		Debug("[face_refine] no face found in the render: leaving it alone")
		return out
	}
	// An edit that kept the picture it edited (a face swap, a hat, a new
	// shirt) changed one face at most, and that face is the one to refine: the
	// largest faces of a group shot are not the swapped one, and refining them
	// puts the reference's face on people the edit never touched. The picture
	// edited is then the scene, never the identity, however big its faces are.
	// A full redraw ("put him on a beach") keeps nothing to compare against,
	// and keeps the largest-first rule.
	candidates := f.refs
	if edited, kept := f.keptEdited(src); kept {
		i, change, ok := mostChangedFace(edited, src, faces)
		if !ok {
			Debug("[face_refine] the edit kept the picture and changed none of its %d face(s) clearly (most %.0f%%): nothing to refine", len(faces), change*100)
			return out
		}
		Log("[face_refine] the edit kept the picture: refining only the face it changed (face %d of %d, %.0f%% changed)", i+1, len(faces), change*100)
		faces = faces[i : i+1]
		candidates = f.refs[1:]
	} else if len(faces) > maxFaceRefines {
		Log("[face_refine] %d faces found, refining the %d largest", len(faces), maxFaceRefines)
		faces = faces[:maxFaceRefines]
	}
	// WHICH source photo carries the identity, decided here rather than taken
	// as "the first one". The slots left over after the crop are usually fewer
	// than the references, and caller order does not answer the question: a
	// face swap passes the picture being EDITED first and the face second, so
	// filling the spare slot in order sends the model the very image the crop
	// was cut out of and drops the only photo that says who the person is.
	ids := identityRefs(candidates)
	if len(ids) == 0 {
		Debug("[face_refine] no face in any of the %d source photo(s): nothing to take an identity from, skipping", len(candidates))
		return out
	}
	// The reference cut to its face: a selfie or a group photo gives the model
	// a face a few hundred pixels across, where the crop it is editing is a
	// face filling 1024. Like for like is what it can copy.
	for i := range ids {
		ids[i] = cropToFace(ids[i])
	}
	f.refs = ids

	// One mutable canvas for the whole pass: with two faces the second
	// composite has to land on top of the first, not on a stale copy.
	canvas := image.NewRGBA(src.Bounds())
	draw.Draw(canvas, src.Bounds(), src, src.Bounds().Min, draw.Src)

	done := 0
	for i, face := range faces {
		box := expandFaceBox(face.box, src.Bounds(), faceCropMargin)
		if box.Empty() {
			continue
		}
		refined, err := f.render(canvas, box)
		if err != nil {
			// Stop rather than continue: a failing backend fails the next one
			// too, and each attempt costs a full render deadline.
			Log("[face_refine] face %d of %d failed, keeping the render as-is: %v", i+1, len(faces), err)
			break
		}
		blendInto(canvas, refined, box, box.Dx()/faceFeatherFraction)
		done++
	}
	if done == 0 {
		return out
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, canvas); err != nil {
		Debug("[face_refine] re-encode failed: %v", err)
		return out
	}
	Log("[face_refine] %q: refined %d face(s) at %d steps", f.backend, done, f.steps())
	return restImageOutcome{b64: base64.StdEncoding.EncodeToString(buf.Bytes())}
}

// render crops box out of the canvas, scales it up to the model's working size,
// and sends it back through the backend with the identity references.
func (f faceRefine) render(canvas image.Image, box image.Rectangle) (image.Image, error) {
	crop := scaleImageTo(subImage(canvas, box), faceWorkPixels, faceWorkPixels)
	var buf bytes.Buffer
	if err := png.Encode(&buf, crop); err != nil {
		return nil, fmt.Errorf("encoding the face crop: %w", err)
	}
	face, err := verifyInputImage("face-crop.png", buf.Bytes())
	if err != nil {
		return nil, err
	}
	out, err := timeImageRender(f.backend, func() (restImageOutcome, error) {
		return f.spec.generate(f.sess, restImageParams{
			prompt:   f.prompt(),
			negative: f.spec.DefaultNegative,
			steps:    f.steps(),
			seed:     f.seed,
			images:   f.slots(face),
		})
	})
	if err != nil {
		return nil, err
	}
	if out.b64 == "" {
		return nil, fmt.Errorf("the refinement render returned a URL rather than image data")
	}
	data, err := base64.StdEncoding.DecodeString(out.b64)
	if err != nil {
		return nil, fmt.Errorf("the refinement render returned invalid base64: %w", err)
	}
	img, _, err := media.DecodeImage(data)
	if err != nil {
		return nil, fmt.Errorf("the refinement render is unreadable: %w", err)
	}
	// The render is only allowed to have changed a face. Anything else it hands
	// back gets stitched into the frame as a square, at face size, and looks
	// exactly like a bug — because it is one, just not this file's.
	if diff, ok := framesHold(crop, img); !ok {
		return nil, fmt.Errorf("the refinement came back as a different picture rather than the same crop with a new face (frame differs by %.0f%%): the backend returned the reference photo or redrew the scene", diff*100)
	}
	return scaleImageTo(img, box.Dx(), box.Dy()), nil
}

// identityRefs picks the source photos that can actually say who someone is,
// most face-forward first.
//
// The measure is how much of the frame the biggest face fills. A portrait — the
// picture somebody passes to mean "this person" — scores high; the scene half
// of a composite scores low or, having no face at all, is dropped entirely. So
// "put this person on a beach" ([person, beach]) and "put this face on that
// photo" ([photo, face]) both resolve to the same reference without either
// caller having to know a slot convention.
//
// Ties keep caller order, so a genuine two-portrait composite is unchanged.
func identityRefs(refs []inputImage) []inputImage {
	fracs := make([]float64, len(refs))
	for i, ref := range refs {
		if fracs[i] = faceFraction(ref); fracs[i] <= 0 {
			Debug("[face_refine] source photo %q has no detectable face: not an identity reference", ref.name)
		}
	}
	picked := pickIdentityRefs(refs, fracs)
	if len(picked) > 0 {
		Debug("[face_refine] identity reference: %q", picked[0].name)
	}
	return picked
}

// pickIdentityRefs drops the faceless references and orders the rest most
// face-forward first. Split from the measuring so the choice can be tested
// without a photograph of a person in the source tree.
func pickIdentityRefs(refs []inputImage, fracs []float64) []inputImage {
	type scored struct {
		img  inputImage
		frac float64
	}
	out := make([]scored, 0, len(refs))
	for i, ref := range refs {
		if i >= len(fracs) || fracs[i] <= 0 {
			continue
		}
		out = append(out, scored{img: ref, frac: fracs[i]})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].frac > out[j].frac })
	picked := make([]inputImage, 0, len(out))
	for _, s := range out {
		picked = append(picked, s.img)
	}
	return picked
}

// faceFraction is the share of img's area taken by its largest face, or 0 when
// there is no face in it (or nothing readable at all — an unreadable reference
// is not an identity, and the render that follows would have failed on it too).
func faceFraction(ref inputImage) float64 {
	img, _, err := media.DecodeImage(ref.data)
	if err != nil {
		return 0
	}
	faces := detectFaces(img) // largest first
	if len(faces) == 0 {
		return 0
	}
	total := area(img.Bounds())
	if total <= 0 {
		return 0
	}
	return float64(area(faces[0].box)) / float64(total)
}

// --- the frame guard ----------------------------------------------------------

const (
	// frameGuardSize is the resolution both frames are reduced to before they
	// are compared. Small on purpose: the question is "is this the same picture
	// with a different face in it", and at 64px a repainted background is
	// obvious while resampling noise and a step or two of extra detail are not.
	frameGuardSize = 64

	// frameGuardBand is how far in from the edge the comparison looks, at guard
	// size. The face sits in the middle of the crop and is SUPPOSED to change;
	// the band is the part the blend feathers into the scene, which must still
	// line up with what surrounds it.
	frameGuardBand = 16

	// frameGuardMaxDiff is the mean per-pixel difference across that band, as a
	// fraction of full scale, above which the render is rejected. A real
	// refinement lands a few percent out — same hair, same collar, same
	// background, marginally different noise. A different picture entirely is
	// not close, so the threshold sits far from both.
	frameGuardMaxDiff = 0.15
)

// framesHold reports whether got is still the picture sent was: same scene,
// same framing, a different face in the middle of it.
//
// This is the check that keeps a misread instruction from reaching the canvas.
// An edit model asked to make one face match another can answer by returning
// the reference photo instead of the edit — and that answer is a perfectly
// valid image, of the right size, arriving through the same code path as a good
// one. Composited, it becomes a square in the middle of the picture containing
// a shrunken copy of another photo. Rejecting it here costs the refinement and
// keeps pass A, which is the trade this whole file already makes everywhere
// else.
func framesHold(sent, got image.Image) (float64, bool) {
	a := grayGrid(sent, frameGuardSize)
	b := grayGrid(got, frameGuardSize)
	var sum, n float64
	for y := 0; y < frameGuardSize; y++ {
		for x := 0; x < frameGuardSize; x++ {
			if x >= frameGuardBand && x < frameGuardSize-frameGuardBand &&
				y >= frameGuardBand && y < frameGuardSize-frameGuardBand {
				continue // the face's own territory
			}
			i := y*frameGuardSize + x
			d := a[i] - b[i]
			if d < 0 {
				d = -d
			}
			sum += float64(d)
			n++
		}
	}
	if n == 0 {
		return 0, true
	}
	diff := sum / n / 255
	return diff, diff <= frameGuardMaxDiff
}

// grayGrid reduces an image to a size x size grayscale grid.
func grayGrid(img image.Image, size int) []float64 {
	small := scaleImageTo(img, size, size)
	out := make([]float64, size*size)
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			r, g, b, _ := small.At(x, y).RGBA()
			// Rec. 601 luma, on the 8-bit scale the threshold is written in.
			out[y*size+x] = (0.299*float64(r) + 0.587*float64(g) + 0.114*float64(b)) / 256
		}
	}
	return out
}

// slots builds the image list for the refinement render: the crop first as the
// subject being edited, then the identity references in the order identityRefs
// settled on — most face-forward first, so the photo that gets cut when there
// are more references than slots is the one least able to say who someone is.
//
// Filled to EXACTLY the backend's slot count. A compose graph errors on a
// partial fill (the same rule cascadeSteps enforces for a normal edit), so when
// there are fewer references than slots the last one repeats. Repeating a
// reference is a no-op for identity — it is the same face twice — where an
// unfilled slot is a hard failure.
func (f faceRefine) slots(face inputImage) []inputImage {
	want := f.spec.MaxImages()
	out := make([]inputImage, 0, want)
	out = append(out, face)
	for i := 0; len(out) < want; i++ {
		if i < len(f.refs) {
			out = append(out, f.refs[i])
			continue
		}
		out = append(out, f.refs[len(f.refs)-1])
	}
	return out
}

// prompt is the refinement instruction in the conventions of the model the
// backend runs, where it is recognised.
func (f faceRefine) prompt() string {
	if comfyEditModel(f.spec.ComfyWorkflow) == comfyQwenImageEdit {
		return faceRefinePromptQwen
	}
	return faceRefinePrompt
}

// steps is the refinement step count: the request's own value never applies
// here. That number was chosen for a full-frame redraw and is usually low on
// purpose — carrying it into this pass would reproduce the exact problem the
// pass exists to fix.
func (f faceRefine) steps() int {
	return TuneInt("tune_image_face_steps")
}

// --- which face, and from where -------------------------------------------------

const (
	// keptEditMaxDiff is the mean per-pixel difference, at frameGuardSize,
	// under which a render is the picture it edited with something changed in
	// it, rather than a new picture. Measured on real renders: two face swaps
	// 2% and 3%; a selfie, a costume and a motorcycle redrawn into one scene
	// 37%, and an edit model handing back its reference photo 32%.
	keptEditMaxDiff = 0.10

	// faceChangeGrid is the size a face's box is reduced to when it is
	// compared with the same box in the picture edited.
	faceChangeGrid = 16

	// faceChangeMin is how different a face has to be from the picture edited
	// to count as the one the edit changed. Measured: a swapped face 35%;
	// faces a swap never touched 1% and 2%; the most-changed face of a swap
	// that failed (the model left every face as it was) 6%.
	faceChangeMin = 0.12

	// identityCropMargin grows a reference's face box before it is cut out:
	// wider than faceCropMargin, because the beard, the hair and the line of
	// the jaw are part of who someone is.
	identityCropMargin = 2.2

	// identityCropMaxFraction is the face share of a reference above which it
	// is left whole: it is already a portrait.
	identityCropMaxFraction = 0.2
)

// keptEdited is the picture this edit was made from, decoded, and whether the
// render kept it: the same scene with something changed, rather than a new
// picture. Only an edit with a picture being edited AND another source can
// say; a single source is both the scene and the identity.
func (f faceRefine) keptEdited(render image.Image) (image.Image, bool) {
	if len(f.refs) < 2 {
		return nil, false
	}
	edited, _, err := media.DecodeImage(f.refs[0].data)
	if err != nil {
		return nil, false
	}
	diff := frameDiff(edited, render)
	Debug("[face_refine] render differs from the picture edited by %.0f%%", diff*100)
	return edited, diff <= keptEditMaxDiff
}

// frameDiff is the mean per-pixel difference between two pictures reduced to
// frameGuardSize, as a fraction of full scale. Reduced, a picture and its
// render at another size or a slightly different aspect still line up.
func frameDiff(a, b image.Image) float64 {
	return gridDiff(grayGrid(a, frameGuardSize), grayGrid(b, frameGuardSize))
}

func gridDiff(a, b []float64) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 1
	}
	var sum float64
	for i := range a {
		d := a[i] - b[i]
		if d < 0 {
			d = -d
		}
		sum += d
	}
	return sum / float64(len(a)) / 255
}

// mostChangedFace is the face in the render that differs most from the same
// place in the picture edited, how much, and whether that is enough to be the
// face the edit changed. Each box is mapped into the picture edited by scale,
// so a render at another size still compares like with like.
func mostChangedFace(edited, render image.Image, faces []faceRegion) (int, float64, bool) {
	eb, rb := edited.Bounds(), render.Bounds()
	if len(faces) == 0 || rb.Dx() == 0 || rb.Dy() == 0 {
		return 0, 0, false
	}
	sx := float64(eb.Dx()) / float64(rb.Dx())
	sy := float64(eb.Dy()) / float64(rb.Dy())
	best, bestDiff := 0, -1.0
	for i, face := range faces {
		r := face.box
		e := image.Rect(
			eb.Min.X+int(float64(r.Min.X-rb.Min.X)*sx), eb.Min.Y+int(float64(r.Min.Y-rb.Min.Y)*sy),
			eb.Min.X+int(float64(r.Max.X-rb.Min.X)*sx), eb.Min.Y+int(float64(r.Max.Y-rb.Min.Y)*sy),
		).Intersect(eb)
		if e.Empty() {
			continue
		}
		d := gridDiff(grayGrid(subImage(render, r), faceChangeGrid), grayGrid(subImage(edited, e), faceChangeGrid))
		if d > bestDiff {
			best, bestDiff = i, d
		}
	}
	if bestDiff < 0 {
		return 0, 0, false
	}
	return best, bestDiff, bestDiff >= faceChangeMin
}

// cropToFace cuts a reference photo down to its largest face, with room for
// hair and beard, or returns it as it was: no face, already a portrait, or
// anything that does not decode or encode.
func cropToFace(ref inputImage) inputImage {
	img, _, err := media.DecodeImage(ref.data)
	if err != nil {
		return ref
	}
	faces := detectFaces(img)
	if len(faces) == 0 {
		return ref
	}
	b := img.Bounds()
	if float64(area(faces[0].box))/float64(area(b)) >= identityCropMaxFraction {
		return ref
	}
	box := expandFaceBox(faces[0].box, b, identityCropMargin)
	if box.Empty() {
		return ref
	}
	// No bigger than the working size: the backend scales to about a
	// megapixel anyway, and a phone photo's face crop is twice that.
	var cut image.Image = subImage(img, box)
	if box.Dx() > faceWorkPixels {
		cut = scaleImageTo(cut, faceWorkPixels, faceWorkPixels)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, cut); err != nil {
		return ref
	}
	face, err := verifyInputImage(strings.TrimSuffix(ref.name, path.Ext(ref.name))+"-face.png", buf.Bytes())
	if err != nil {
		return ref
	}
	Debug("[face_refine] reference %q cut to its face (%dx%d of %dx%d)", ref.name, box.Dx(), box.Dy(), b.Dx(), b.Dy())
	return face
}

// --- geometry ----------------------------------------------------------------

// expandFaceBox grows a detector square around its centre by margin and clamps
// it inside bounds, staying square.
//
// Square matters: the crop is scaled to a square working size, and feeding a
// stretched face to a model that has only ever seen unstretched ones is its own
// source of drift. When the grown square will not fit — a face near an edge, or
// a big face in a small frame — it shrinks to fit rather than being cropped to
// a rectangle, then slides back inside the frame.
func expandFaceBox(box, bounds image.Rectangle, margin float64) image.Rectangle {
	if box.Empty() || bounds.Empty() || margin <= 0 {
		return image.Rectangle{}
	}
	side := box.Dx()
	if box.Dy() > side {
		side = box.Dy()
	}
	side = int(float64(side) * margin)
	if side > bounds.Dx() {
		side = bounds.Dx()
	}
	if side > bounds.Dy() {
		side = bounds.Dy()
	}
	if side <= 0 {
		return image.Rectangle{}
	}
	// Centre on the face, then slide whole so the square stays intact.
	x := box.Min.X + box.Dx()/2 - side/2
	y := box.Min.Y + box.Dy()/2 - side/2
	if x < bounds.Min.X {
		x = bounds.Min.X
	}
	if y < bounds.Min.Y {
		y = bounds.Min.Y
	}
	if x+side > bounds.Max.X {
		x = bounds.Max.X - side
	}
	if y+side > bounds.Max.Y {
		y = bounds.Max.Y - side
	}
	return image.Rect(x, y, x+side, y+side)
}

// subImage returns the r-sized view of src, copied when src cannot slice.
func subImage(src image.Image, r image.Rectangle) image.Image {
	type subImager interface {
		SubImage(image.Rectangle) image.Image
	}
	if s, ok := src.(subImager); ok {
		return s.SubImage(r)
	}
	out := image.NewRGBA(r)
	draw.Draw(out, r, src, r.Min, draw.Src)
	return out
}

// resizeImage scales src to w x h. CatmullRom rather than a cheaper kernel
// because this runs twice on the region the whole pass is about: up to the
// working size and back down again, where a soft resampler would give back the
// detail the render just bought.
func scaleImageTo(src image.Image, w, h int) *image.RGBA {
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	xdraw.CatmullRom.Scale(out, out.Bounds(), src, src.Bounds(), xdraw.Over, nil)
	return out
}

// blendInto composites src into dst over the region r, fading it out over a
// feather-wide band at the edges.
//
// The band is what makes the stitch invisible. Even a good refinement differs
// slightly from its surroundings in white balance and noise, and a hard edge
// turns that difference into a visible rectangle around someone's head —
// exactly the artefact that makes an edit look edited.
func blendInto(dst *image.RGBA, src image.Image, r image.Rectangle, feather int) {
	r = r.Intersect(dst.Bounds())
	if r.Empty() {
		return
	}
	if feather < 1 {
		feather = 1
	}
	// Cap against the deepest pixel the region actually HAS, which is
	// (side-1)/2 and not side/2: on an even-sided region the centre sits one
	// short of half, so a band of side/2 never reaches full strength and the
	// refined face lands permanently semi-transparent. A region too small to
	// hold any band at all blends hard rather than not at all.
	if deepest := (minInt(r.Dx(), r.Dy()) - 1) / 2; feather > deepest {
		feather = deepest
	}
	sb := src.Bounds()
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			a := edgeAlpha(x-r.Min.X, y-r.Min.Y, r.Dx(), r.Dy(), feather)
			if a <= 0 {
				continue
			}
			sr, sg, sb8, _ := src.At(sb.Min.X+x-r.Min.X, sb.Min.Y+y-r.Min.Y).RGBA()
			dr, dg, db, da := dst.At(x, y).RGBA()
			dst.SetRGBA(x, y, color.RGBA{
				R: mix8(sr, dr, a), G: mix8(sg, dg, a), B: mix8(sb8, db, a), A: uint8(da >> 8),
			})
		}
	}
}

// edgeAlpha is the blend weight at (x,y) inside a w x h region: 0 on the border,
// rising linearly to 1 once feather pixels in. A feather of 0 or less means the
// region is too small to fade across, so it copies straight.
func edgeAlpha(x, y, w, h, feather int) float64 {
	if feather < 1 {
		return 1
	}
	d := minInt(minInt(x, w-1-x), minInt(y, h-1-y))
	if d >= feather {
		return 1
	}
	if d <= 0 {
		return 0
	}
	return float64(d) / float64(feather)
}

// mix8 blends two 16-bit channel values by weight a and returns an 8-bit one.
func mix8(src, dst uint32, a float64) uint8 {
	v := float64(src)*a + float64(dst)*(1-a)
	if v < 0 {
		v = 0
	}
	if v > 65535 {
		v = 65535
	}
	return uint8(int(v) >> 8)
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
