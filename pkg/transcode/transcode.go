// Package transcode builds live ffmpeg encodes for players that cannot take the source file
// directly. A live encode has no file on disk, so it also estimates how many bytes the stream
// will produce for clients that display a file size.
package transcode

import (
	"fmt"
	"math"
	"os/exec"
	"sort"
	"strconv"
	"strings"
)

// Codecs a client can be offered. The encoder behind them is selected per machine;
// x264 is the CPU fallback and also serves h264 when no hardware encoder is usable.
const (
	CodecH264 = "h264"
	CodecHEVC = "hevc"
	CodecAV1  = "av1"
	CodecX264 = "x264"
)

var codecOrder = []string{CodecH264, CodecHEVC, CodecAV1, CodecX264}

// Codecs returns the supported codec names in display order.
func Codecs() []string { return append([]string(nil), codecOrder...) }

// IsCodec reports whether name is a supported codec.
func IsCodec(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case CodecH264, CodecHEVC, CodecAV1, CodecX264:
		return true
	}
	return false
}

// ParseCodecs normalises and deduplicates a codec list, dropping unknown names.
func ParseCodecs(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, name := range in {
		name = strings.ToLower(strings.TrimSpace(name))
		if !IsCodec(name) || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

// StreamName is a codec's short name in a player's stream list, e.g. "H264".
func StreamName(codec string) string {
	switch codec {
	case CodecH264:
		return "H264"
	case CodecHEVC:
		return "HEVC"
	case CodecAV1:
		return "AV1"
	case CodecX264:
		return "x264"
	}
	return strings.ToUpper(codec)
}

const (
	// DefaultBitrateMbps is the video bitrate offered when none is configured.
	DefaultBitrateMbps = 20
	// MaxBitrates is how many video bitrates can be offered for each codec.
	MaxBitrates = 4

	minBitrateMbps = 1
	maxBitrateMbps = 200
)

// ValidBitrateMbps reports whether mbps is a video bitrate a transcode can be asked for.
func ValidBitrateMbps(mbps int) bool {
	return mbps >= minBitrateMbps && mbps <= maxBitrateMbps
}

// ParseBitrates returns the first MaxBitrates valid video bitrates (1-200 Mbps) without
// repeats, lowest first. An empty result means DefaultBitrateMbps.
func ParseBitrates(in []int) []int {
	seen := map[int]bool{}
	var out []int
	for _, mbps := range in {
		if mbps < minBitrateMbps || mbps > maxBitrateMbps || seen[mbps] {
			continue
		}
		seen[mbps] = true
		out = append(out, mbps)
		if len(out) == MaxBitrates {
			break
		}
	}
	sort.Ints(out)
	return out
}

// CodecLabel names a codec without an encoder, for streams whose encoder is not known, such
// as one this machine cannot encode.
func CodecLabel(codec string) string {
	switch strings.ToLower(codec) {
	case CodecHEVC:
		return "HEVC"
	case CodecAV1:
		return "AV1"
	case CodecX264:
		return "H.264 (x264)"
	default:
		return "H.264"
	}
}

const (
	// defaultGOPFPS sizes the keyframe interval when the source frame rate is unknown.
	defaultGOPFPS = 60

	// initialBurstSeconds is how much of the input is encoded ahead of realtime after a start
	// or seek, so playback resumes without waiting for a realtime-paced buffer to fill.
	initialBurstSeconds = 6

	// qualityGOPSeconds is the keyframe spacing of a quality download encode. Fewer keyframes
	// leave more of the bitrate for detail.
	qualityGOPSeconds = 5
)

// Options describe a live encode.
type Options struct {
	BitrateMbps int // target video bitrate
	AudioKbps   int // target audio bitrate
	MaxHeight   int // cap the output height; 0 keeps the source resolution

	// Quality selects a download encode: slower presets, no playback pacing, and no limits
	// that only matter for real-time playback. Free GPU memory does not shrink or refuse it.
	Quality bool
}

func (o Options) normalized() Options {
	if o.BitrateMbps <= 0 {
		o.BitrateMbps = 20
	}
	if o.AudioKbps <= 0 {
		o.AudioKbps = 128
	}
	if o.MaxHeight < 0 {
		o.MaxHeight = 0
	}
	return o
}

// capability is what one codec can encode. H.264 encoders commonly stop at 4096x4096;
// HEVC and AV1 reach 8192x8192. PixelBudget is a conservative pixels-per-second estimate
// for a fast preset, used to decide whether the source frame rate fits.
type capability struct {
	maxWidth, maxHeight int
	pixelBudget         float64
}

var nvencCapabilities = map[string]capability{
	CodecH264: {4096, 4096, 2.0e9},
	CodecHEVC: {8192, 8192, 2.2e9},
	CodecAV1:  {8192, 8192, 1.4e9},
	CodecX264: {8192, 8192, 0.9e9},
}

var vaapiCapabilities = map[string]capability{
	CodecH264: {4096, 4096, 1.6e9},
	CodecHEVC: {8192, 8192, 1.8e9},
	CodecAV1:  {8192, 8192, 1.2e9},
	CodecX264: {8192, 8192, 0.9e9},
}

var qsvCapabilities = map[string]capability{
	CodecH264: {4096, 4096, 1.8e9},
	CodecHEVC: {8192, 8192, 2.0e9},
	CodecAV1:  {8192, 8192, 1.2e9},
	CodecX264: {8192, 8192, 0.9e9},
}

// cpuCapabilities are the software encoders' frame size limits, used for quality download
// encodes. libx264, libx265 and SVT-AV1 all encode up to 8192x8192; no pixel budget applies
// because a download does not have to keep up with playback.
var cpuCapabilities = map[string]capability{
	CodecH264: {8192, 8192, 0},
	CodecHEVC: {8192, 8192, 0},
	CodecAV1:  {8192, 8192, 0},
	CodecX264: {8192, 8192, 0},
}

// Plan is the resolved output for one codec: the encoder and hardware device, the size it
// will encode at, the frame rate it will cap to, and any user-facing notes about adjustments.
type Plan struct {
	Codec       string
	Encoder     string
	Backend     Backend
	Width       int
	Height      int
	FPS         float64 // 0 = keep the source frame rate
	Scale       bool
	Unavailable bool
	Notes       []string

	GOP          int  // frames between keyframes; 0 leaves it to the encoder
	InitialBurst bool // ffmpeg can read the start of the input ahead of realtime

	// Decoder is the ffmpeg decoder that decodes the source on the encoder's GPU (NVDEC with
	// NVENC, Quick Sync with Quick Sync), or empty to decode on the CPU. See WithGPUDecode.
	Decoder string

	convertOnGPU     bool // GPU frames are converted to 8-bit NV12 before the encoder
	gpuDecodeVRAMMiB int  // GPU memory of an NVENC encode and its decoder when the GPU decodes
}

// Label names the stream for clients that show the codec and encoder.
func (p Plan) Label() string {
	if p.Backend.Name == "" {
		return CodecLabel(p.Codec)
	}
	return p.Backend.LabelFor(p.Codec)
}

// vramNeedMiB estimates NVENC's VRAM for an output size when the source is decoded on the CPU.
// The figures come from measurements on Blackwell with the output blocked, as when a player
// pauses and every frame queue in ffmpeg fills: about 0.7 GB at 1080p, 0.9-1.1 GB at 4K and
// 1.1-1.4 GB for HEVC at 6-8K. AV1 takes 1.6 GB at 6K and 2.2 GB at 7K, and more than 2.5 GB at
// 8K. x264 and the VAAPI/QSV paths use no dedicated VRAM measurement here.
func vramNeedMiB(codec string, width, height int) int {
	if codec == CodecX264 || width <= 0 || height <= 0 {
		return 0
	}
	mp := float64(width) * float64(height) / 1e6
	switch {
	case height <= 1080:
		return int(480 + mp*120)
	case height <= 2160:
		switch codec {
		case CodecAV1:
			return int(620 + mp*60)
		case CodecHEVC:
			return int(600 + mp*40)
		default:
			return int(720 + mp*45)
		}
	default:
		switch codec {
		case CodecAV1:
			return int(900 + mp*60)
		case CodecHEVC:
			return int(680 + mp*28)
		default:
			return int(650 + mp*30)
		}
	}
}

const vramSafetyMiB = 256

// fitsVRAM reports whether an encode of this size fits in freeVRAMMiB. A free value of 0
// means the free memory is unknown, in which case no judgement is made.
func fitsVRAM(codec string, width, height, freeVRAMMiB int) bool {
	if freeVRAMMiB <= 0 {
		return true
	}
	return vramNeedMiB(codec, width, height)+vramSafetyMiB <= freeVRAMMiB
}

// scaleToHeight fits width x height inside a target height, keeping aspect and even sides.
func scaleToHeight(width, height, targetHeight int) (int, int) {
	if height <= 0 || width <= 0 || height <= targetHeight {
		return width, height
	}
	return even(int(float64(width) * float64(targetHeight) / float64(height))), even(targetHeight)
}

// FreeVRAM returns the free memory of the visible GPU with the most room and its index.
// ffmpeg defaults to GPU 0, so the index is passed to it. Unknown or unavailable values
// are returned as 0, 0.
func FreeVRAM() (freeMiB, gpuIndex int) {
	out, err := exec.Command("nvidia-smi", "--query-gpu=index,memory.free", "--format=csv,noheader,nounits").Output()
	if err != nil {
		return 0, 0
	}
	best := -1
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Split(line, ",")
		if len(fields) != 2 {
			continue
		}
		idx, err1 := strconv.Atoi(strings.TrimSpace(fields[0]))
		free, err2 := strconv.Atoi(strings.TrimSpace(fields[1]))
		if err1 != nil || err2 != nil {
			continue
		}
		if free > best {
			best, gpuIndex, freeMiB = free, idx, free
		}
	}
	if best < 0 {
		return 0, 0
	}
	return freeMiB, gpuIndex
}

// PlanFor works out how a codec handles a source on the detected hardware. Sources larger
// than the codec's limit are scaled down to fit; for NVENC, if free VRAM is known and the
// encode would not fit, the output is scaled down until it does, or marked unavailable. A
// frame rate the encoder cannot sustain is limited to 30 fps. Both adjustments are reported
// in Notes so the client can see why.
func PlanFor(codec string, opts Options, srcWidth, srcHeight int, srcFPS float64, freeVRAMMiB int) Plan {
	encoders := map[string]string{
		CodecH264: "h264_nvenc",
		CodecHEVC: "hevc_nvenc",
		CodecAV1:  "av1_nvenc",
	}
	backend := Backend{
		Name:        BackendNVENC,
		Label:       "NVENC",
		Encoders:    encoders,
		GPUIndex:    0,
		FreeVRAMMiB: freeVRAMMiB,
	}
	cpu := Backend{
		Name:     BackendCPU,
		Label:    "CPU (x264)",
		Encoders: map[string]string{CodecH264: "libx264", CodecX264: "libx264"},
	}
	hw := Hardware{Preferred: backend, Available: []Backend{backend, cpu}}
	return PlanForEncoder(codec, hw, opts, srcWidth, srcHeight, srcFPS)
}

// PlanForEncoder is the same planning step using the hardware detected on this machine.
// The backend can differ per codec when one GPU lacks a particular encoder.
func PlanForEncoder(codec string, hw Hardware, opts Options, srcWidth, srcHeight int, srcFPS float64) Plan {
	o := opts.normalized()
	if !IsCodec(codec) {
		codec = CodecH264
	}
	backend, ok := hw.BackendFor(codec)
	if !ok {
		return Plan{
			Codec:       codec,
			Unavailable: true,
			Notes:       []string{fmt.Sprintf("%s is not available on this machine", CodecLabel(codec))},
		}
	}
	cap := capabilityFor(backend.Name, codec)
	if o.Quality && backend.Name == BackendCPU {
		if c, ok := cpuCapabilities[codec]; ok {
			cap = c
		}
	}
	p := Plan{Codec: codec, Encoder: backend.Encoder(codec), Backend: backend, InitialBurst: hw.InitialBurst}

	width, height := srcWidth, srcHeight
	if width > 0 && height > 0 {
		if o.MaxHeight > 0 && height > o.MaxHeight {
			width = int(float64(width) * float64(o.MaxHeight) / float64(height))
			height = o.MaxHeight
			p.Notes = append(p.Notes, fmt.Sprintf("height capped at %dp", o.MaxHeight))
		}
		if cap.maxWidth > 0 && (width > cap.maxWidth || height > cap.maxHeight) {
			factor := math.Min(float64(cap.maxWidth)/float64(width), float64(cap.maxHeight)/float64(height))
			fromW, fromH := width, height
			width = int(float64(width) * factor)
			height = int(float64(height) * factor)
			p.Notes = append(p.Notes, fmt.Sprintf("scaled from %dx%d; %s tops out at %dx%d",
				fromW, fromH, p.Label(), cap.maxWidth, cap.maxHeight))
		}
		width, height = even(width), even(height)

		// A download is not bound to real time, so it does not have to fit in the free GPU
		// memory: its encoder falls back to the CPU if the GPU cannot take it.
		if !o.Quality {
			if freeVRAMMiB := p.freeVRAM(); freeVRAMMiB > 0 && !fitsVRAM(codec, width, height, freeVRAMMiB) {
				originalW, originalH := width, height
				fitted := false
				for _, target := range []int{2160, 1440, 1080, 720} {
					w, h := scaleToHeight(originalW, originalH, target)
					if w == originalW && h == originalH {
						continue
					}
					if fitsVRAM(codec, w, h, freeVRAMMiB) {
						width, height = w, h
						fitted = true
						p.Notes = append(p.Notes, fmt.Sprintf("scaled to %dx%d to fit %d MiB free VRAM", w, h, freeVRAMMiB))
						break
					}
				}
				if !fitted {
					p.Unavailable = true
					p.Notes = append(p.Notes, fmt.Sprintf("not enough free VRAM for %s at this size (%d MiB free)", p.Label(), freeVRAMMiB))
				}
			}
		}

		p.Width, p.Height = width, height
		p.Scale = width != srcWidth || height != srcHeight
	}

	target := math.Round(srcFPS*100) / 100
	if target > 60 {
		target = 60
		p.Notes = append(p.Notes, "limited to 60 fps")
	}
	if !o.Quality && target > 0 && width > 0 && height > 0 {
		maxFPS := cap.pixelBudget / float64(width*height)
		if target > maxFPS && target > 30 {
			p.Notes = append(p.Notes, fmt.Sprintf("%.0f fps is too much for %s at %dx%d; using 30 fps",
				srcFPS, p.Label(), width, height))
			target = 30
		} else if target > maxFPS {
			p.Notes = append(p.Notes, fmt.Sprintf("%s may not sustain %.0f fps at %dx%d",
				p.Label(), target, width, height))
		}
	}
	if target > 0 && target != math.Round(srcFPS*100)/100 {
		p.FPS = target
	}
	gopFPS := target
	if gopFPS <= 0 {
		gopFPS = defaultGOPFPS
	}
	gopSeconds := float64(ChunkSeconds)
	if o.Quality {
		gopSeconds = qualityGOPSeconds
	}
	p.GOP = int(math.Round(gopSeconds * gopFPS))
	return p
}

// PlanForQuality chooses the encoder for a quality download encode. Free GPU memory is not
// considered: the output keeps the source size and frame rate, and the encoder falls back to
// the CPU when the GPU cannot take the encode (see Plan.SoftwarePlan). A hardware encoder is
// used when the machine has one for the codec; otherwise the CPU encoder for that codec is
// used.
func PlanForQuality(codec string, hw Hardware, opts Options, srcWidth, srcHeight int, srcFPS float64) Plan {
	opts.Quality = true
	codec = strings.ToLower(strings.TrimSpace(codec))
	if !IsCodec(codec) {
		codec = CodecH264
	}
	if backend, ok := hw.BackendFor(codec); ok {
		return PlanForEncoder(codec, Hardware{Preferred: backend, Available: []Backend{backend}, InitialBurst: hw.InitialBurst}, opts, srcWidth, srcHeight, srcFPS)
	}
	if backend, ok := hw.softwareBackend(codec); ok {
		return PlanForEncoder(codec, Hardware{Preferred: backend, Available: []Backend{backend}, InitialBurst: hw.InitialBurst}, opts, srcWidth, srcHeight, srcFPS)
	}
	return Plan{
		Codec:       codec,
		Unavailable: true,
		Notes:       []string{fmt.Sprintf("%s is not available on this machine", CodecLabel(codec))},
	}
}

// SoftwarePlan returns the plan with the same codec, size and frame rate encoded on the CPU,
// for when the hardware encoder fails. ok is false when the plan already encodes on the CPU or
// no CPU encoder exists for its codec.
func (p Plan) SoftwarePlan(hw Hardware) (Plan, bool) {
	if p.Unavailable || p.Backend.Name == BackendCPU {
		return Plan{}, false
	}
	backend, ok := hw.softwareBackend(p.Codec)
	if !ok {
		return Plan{}, false
	}
	q := p
	q.Encoder = backend.Encoder(p.Codec)
	q.Backend = backend
	q.Decoder = ""
	q.convertOnGPU = false
	q.gpuDecodeVRAMMiB = 0
	return q, true
}

// SourceVideo is what choosing a decoder needs to know about the source's video stream.
type SourceVideo struct {
	Codec  string // as ffprobe names it, e.g. "hevc"
	Width  int
	Height int
	PixFmt string // as ffprobe names it, e.g. "yuv420p10le"; empty when unknown
}

// sourceFormat reads the bit depth and chroma layout from an ffprobe pixel format. An unknown
// format is treated as a 10-bit 4:2:0 source, which needs the most decoder memory of the
// formats every NVDEC generation decodes.
func sourceFormat(pixFmt string) (highBitDepth, chroma420 bool) {
	switch f := strings.ToLower(strings.TrimSpace(pixFmt)); {
	case f == "":
		return true, true
	case f == "yuv420p" || f == "yuvj420p" || f == "nv12":
		return false, true
	case strings.HasPrefix(f, "yuv420p1") || strings.HasPrefix(f, "p010") || strings.HasPrefix(f, "p012") || strings.HasPrefix(f, "p016"):
		return true, true
	default:
		return false, false
	}
}

// Coefficients of gpuDecodeVRAMNeedMiB for 8-bit frames: a fixed part in MiB, then MiB per
// megapixel of the source and, by output codec, of the output.
const (
	gpuDecodeBaseMiB = 690.0
	gpuDecodeSrcMiB  = 22.5
)

var gpuDecodeOutMiB = map[string]float64{CodecH264: 70.5, CodecHEVC: 42.5, CodecAV1: 74.5}

// gpuDecodeVRAMNeedMiB estimates the GPU memory of an NVENC encode at outWidth x outHeight whose
// srcWidth x srcHeight source is decoded by NVDEC on the same GPU, decoder included. The
// decoder keeps reference surfaces at the source size, and with the output blocked, as when a
// player pauses, ffmpeg's queues fill with frames at the output size, so both sizes count. The
// estimates sit 5-20% above peaks measured with jellyfin-ffmpeg 8.1 on Blackwell: an 8-bit 8K
// source took about 1.9 GB encoded as H.264 at 4096x2048 and 2.4 GB as HEVC at full size, and
// AV1 kept at full size above 7K did not fit in 2.5 GB. 10-bit 7-8K sources did not fit in
// 2.5 GB even at 4096x2048, so their frames are counted at twice the size.
func gpuDecodeVRAMNeedMiB(codec string, srcWidth, srcHeight, outWidth, outHeight int, highBitDepth bool) int {
	src := float64(srcWidth) * float64(srcHeight) / 1e6
	out := float64(outWidth) * float64(outHeight) / 1e6
	base, perSrc, perOut := gpuDecodeBaseMiB, gpuDecodeSrcMiB, gpuDecodeOutMiB[codec]
	if perOut == 0 {
		perOut = gpuDecodeOutMiB[CodecH264]
	}
	if highBitDepth {
		perSrc, perOut = perSrc*2, perOut*2
	}
	return int(base + src*perSrc + out*perOut)
}

// MayDecodeOnGPU reports whether WithGPUDecode could move decoding of a width x height source
// in codec to the GPU, so callers can skip reading the source's pixel format when it cannot.
func (p Plan) MayDecodeOnGPU(codec string, width, height int) bool {
	return !p.Unavailable && p.Backend.decodesOnGPU(codec, width, height)
}

// NeedsPixFmt reports whether choosing the GPU decoder depends on the source's pixel format.
// NVENC needs the bit depth to size the decoder's memory; Quick Sync converts any format it
// decodes, so an unknown one only means its frames are converted.
func (p Plan) NeedsPixFmt() bool {
	return p.Backend.Name == BackendNVENC
}

// Intel GPUs decode H.264 only up to 4096x2304; larger H.264 sources are decoded on the CPU
// rather than failing on the GPU first. See Backend.gpuDecodeTooLarge.
const (
	qsvH264MaxWidth  = 4096
	qsvH264MaxHeight = 2304
)

// WithGPUDecode returns the plan with the source decoded on the encoder's GPU when that GPU
// has a decoder for it and, with NVENC, enough free memory for the decoder and encoder
// together. Frames then stay on the GPU and are scaled there (by NVDEC itself, or by Quick
// Sync's video processor), which takes most of the work of a large source off the CPU.
// Otherwise the plan is returned unchanged and decodes on the CPU. The GPU can still reject a
// source it has a decoder for, such as a codec an older Intel GPU cannot decode or an H.264
// frame wider than an older NVIDIA GPU supports, so callers should be ready to retry with
// CPUDecode.
func (p Plan) WithGPUDecode(src SourceVideo) Plan {
	if p.Unavailable || p.Backend.gpuDecoder(src.Codec) == "" || src.Width <= 0 || src.Height <= 0 {
		return p
	}
	highBitDepth, chroma420 := sourceFormat(src.PixFmt)
	switch {
	case p.Backend.gpuDecodeTooLarge(src.Codec, src.Width, src.Height):
		p.Notes = append(p.Notes, fmt.Sprintf("decoding on the CPU; Quick Sync decodes H.264 only up to %dx%d", qsvH264MaxWidth, qsvH264MaxHeight))
		return p
	case !chroma420:
		p.Notes = append(p.Notes, fmt.Sprintf("decoding on the CPU; the GPU decodes only 4:2:0 video, not %s", src.PixFmt))
		return p
	case highBitDepth && !p.Backend.ConvertOnGPU && src.PixFmt == "":
		p.Notes = append(p.Notes, "decoding on the CPU; the source's pixel format could not be read")
		return p
	case highBitDepth && !p.Backend.ConvertOnGPU:
		p.Notes = append(p.Notes, fmt.Sprintf("decoding on the CPU; this ffmpeg has no scale_cuda filter to convert %s on the GPU", src.PixFmt))
		return p
	}
	if p.Backend.Name == BackendNVENC {
		need := gpuDecodeVRAMNeedMiB(p.Codec, src.Width, src.Height, p.Width, p.Height, highBitDepth)
		if free := p.freeVRAM(); free > 0 && need+vramSafetyMiB > free {
			p.Notes = append(p.Notes, fmt.Sprintf("decoding on the CPU; decoding and encoding on the GPU needs about %d MiB, but %d MiB is free", need+vramSafetyMiB, free))
			return p
		}
		p.gpuDecodeVRAMMiB = need
		p.convertOnGPU = p.Backend.ConvertOnGPU
	} else {
		// Quick Sync shares system memory, so there is no GPU memory to fit. Its video
		// processor converts only frames that need it.
		p.convertOnGPU = highBitDepth
	}
	p.Decoder = p.Backend.gpuDecoder(src.Codec)
	return p
}

// CPUDecode returns the plan with the source decoded on the CPU. The output is the same.
func (p Plan) CPUDecode() Plan {
	p.Decoder, p.convertOnGPU, p.gpuDecodeVRAMMiB = "", false, 0
	return p
}

func capabilityFor(backend, codec string) capability {
	var table map[string]capability
	switch backend {
	case BackendVAAPI:
		table = vaapiCapabilities
	case BackendQSV:
		table = qsvCapabilities
	default:
		table = nvencCapabilities
	}
	if cap, ok := table[codec]; ok {
		return cap
	}
	return nvencCapabilities[CodecH264]
}

func (p Plan) freeVRAM() int {
	if p.Backend.Name != BackendNVENC {
		return 0
	}
	return p.Backend.FreeVRAMMiB
}

// preset picks an NVENC preset fast enough for the output pixel rate. Large frames need the
// fastest presets to hold 60 fps; smaller ones can afford better quality.
func (p Plan) preset() string {
	fps := p.FPS
	if fps <= 0 {
		fps = 30
	}
	rate := float64(p.Width) * float64(p.Height) * fps
	switch {
	case rate > 1.2e9:
		return "p1"
	case rate > 0.8e9:
		return "p2"
	case rate > 0.4e9:
		return "p3"
	default:
		return "p4"
	}
}

// qsvPreset maps the same pixel-rate thresholds onto Quick Sync's preset names.
func (p Plan) qsvPreset() string {
	fps := p.FPS
	if fps <= 0 {
		fps = 30
	}
	rate := float64(p.Width) * float64(p.Height) * fps
	switch {
	case rate > 1.2e9:
		return "veryfast"
	case rate > 0.8e9:
		return "faster"
	case rate > 0.4e9:
		return "fast"
	default:
		return "medium"
	}
}

// VirtualSize estimates the bytes a live encode of durationSeconds will produce at the
// configured bitrates.
func (o Options) VirtualSize(durationSeconds float64) int64 {
	o = o.normalized()
	if durationSeconds <= 0 {
		return 0
	}
	bitsPerSecond := float64(o.BitrateMbps)*1_000_000 + float64(o.AudioKbps)*1000
	return int64(durationSeconds * bitsPerSecond / 8)
}

func even(n int) int {
	if n > 0 && n%2 == 1 {
		return n - 1
	}
	return n
}

// Args returns the ffmpeg arguments that stream path as fragmented MP4 on stdout, starting at
// seekSeconds. The encode is paced at playback speed, so a long file is not encoded ahead of
// the player. gpuIndex overrides the plan's NVENC GPU when it is not negative.
func Args(ffmpegPath, path string, seekSeconds float64, opts Options, p Plan, gpuIndex int) []string {
	if gpuIndex >= 0 {
		p.Backend.GPUIndex = gpuIndex
	}
	args := inputArgs(ffmpegPath, path, seekSeconds, p, true)
	args = append(args, videoArgs(opts, p)...)
	o := opts.normalized()
	args = append(args,
		"-c:a", "aac", "-b:a", fmt.Sprintf("%dk", o.AudioKbps), "-ac", "2",
		"-movflags", "+frag_keyframe+empty_moov+default_base_moof",
		"-f", "mp4", "pipe:1",
	)
	return args
}

// DownloadArgs returns the ffmpeg arguments that encode path once as a quality fragmented MP4
// on stdout, with no playback pacing and the slower presets a download can afford.
func DownloadArgs(ffmpegPath, path string, opts Options, p Plan) []string {
	opts.Quality = true
	args := inputArgs(ffmpegPath, path, 0, p, false)
	args = append(args, videoArgs(opts, p)...)
	o := opts.normalized()
	args = append(args,
		"-c:a", "aac", "-b:a", fmt.Sprintf("%dk", o.AudioKbps), "-ac", "2",
		"-movflags", "+frag_keyframe+empty_moov+default_base_moof",
		"-f", "mp4", "pipe:1",
	)
	return args
}

// TestArgs runs the same encoder as Args but unpaced and for a short duration, writing a real
// fragmented MP4. That catches device, filter and muxer problems a plain encoder listing misses.
func TestArgs(ffmpegPath, path string, durationSeconds float64, opts Options, p Plan, out string) []string {
	args := inputArgs(ffmpegPath, path, 0, p, false)
	args = append(args, "-t", strconv.FormatFloat(durationSeconds, 'f', 3, 64))
	args = append(args, videoArgs(opts, p)...)
	args = append(args,
		"-an",
		"-progress", "pipe:1",
		"-y",
		"-movflags", "+frag_keyframe+empty_moov+default_base_moof",
		"-f", "mp4", out,
	)
	return args
}

func inputArgs(ffmpegPath, path string, seekSeconds float64, p Plan, paced bool) []string {
	args := []string{ffmpegPath, "-hide_banner", "-loglevel", "error", "-nostdin"}
	if seekSeconds > 0 {
		args = append(args, "-ss", strconv.FormatFloat(seekSeconds, 'f', 3, 64))
	}
	args = append(args, p.Backend.preInputArgs()...)
	args = append(args, p.decoderArgs()...)
	if paced {
		if p.InitialBurst {
			args = append(args, "-readrate", "1", "-readrate_initial_burst", strconv.Itoa(initialBurstSeconds))
		} else {
			args = append(args, "-re")
		}
	}
	args = append(args, "-i", path)
	return args
}

// decoderArgs select the GPU decoder, whose frames stay in GPU memory. NVDEC scales them itself
// when the plan scales; Quick Sync frames are scaled by vpp_qsv (see videoFilter) and decoded
// on the device preInputArgs creates. A decoder that runs out of GPU memory keeps failing on
// every packet without ending the encode, so decode errors stop ffmpeg (-xerror).
func (p Plan) decoderArgs() []string {
	if p.Decoder == "" {
		return nil
	}
	if p.Backend.Name == BackendQSV {
		return []string{
			"-xerror",
			"-hwaccel", "qsv", "-hwaccel_device", "hw", "-hwaccel_output_format", "qsv",
			"-c:v", p.Decoder,
		}
	}
	gpu := strconv.Itoa(max(p.Backend.GPUIndex, 0))
	args := []string{
		"-xerror",
		"-hwaccel", "cuda", "-hwaccel_device", gpu, "-hwaccel_output_format", "cuda",
		"-c:v", p.Decoder,
	}
	if p.Scale && p.Width > 0 && p.Height > 0 {
		args = append(args, "-resize", fmt.Sprintf("%dx%d", p.Width, p.Height))
	}
	return args
}

func videoArgs(opts Options, p Plan) []string {
	o := opts.normalized()
	videoKbps := o.BitrateMbps * 1000
	encoder := p.Encoder
	if encoder == "" {
		encoder = defaultEncoder(p.Backend.Name, p.Codec)
	}

	var args []string
	switch p.Backend.Name {
	case BackendCPU:
		preset := "veryfast"
		if o.Quality {
			preset = qualityCPUPreset(encoder)
		}
		args = append(args, "-c:v", encoder, "-preset", preset)
	case BackendVAAPI:
		args = append(args, "-c:v", encoder, "-rc_mode", "VBR")
	case BackendQSV:
		preset := p.qsvPreset()
		if o.Quality {
			preset = "veryslow"
		}
		args = append(args, "-c:v", encoder, "-preset", preset, "-global_quality", "23")
	default:
		if o.Quality {
			args = append(args, "-c:v", encoder, "-preset", "p7", "-tune", "hq", "-rc", "vbr", "-multipass", "fullres", "-cq", "23")
		} else {
			args = append(args, "-c:v", encoder, "-preset", p.preset(), "-rc", "vbr", "-cq", "23")
		}
		if p.Backend.GPUIndex >= 0 && p.Backend.GPUIndex != 0 {
			args = append(args, "-gpu", strconv.Itoa(p.Backend.GPUIndex))
		} else if p.Backend.GPUIndex == 0 {
			args = append(args, "-gpu", "0")
		}
	}

	if p.GOP > 0 {
		args = append(args, "-g", strconv.Itoa(p.GOP))
	}

	if o.Quality && strings.HasPrefix(encoder, "libsvtav1") {
		// SVT-AV1 takes an average bitrate without VBV limits in this ffmpeg build.
		args = append(args, "-b:v", fmt.Sprintf("%dk", videoKbps))
	} else {
		args = append(args,
			"-b:v", fmt.Sprintf("%dk", videoKbps),
			"-maxrate", fmt.Sprintf("%dk", videoKbps),
			"-bufsize", fmt.Sprintf("%dk", videoKbps*2),
		)
	}

	if filter := videoFilter(p); filter != "" {
		args = append(args, "-vf", filter)
	}
	if p.FPS > 0 {
		args = append(args, "-r", strconv.FormatFloat(p.FPS, 'f', 3, 64))
	}
	if p.Backend.Name != BackendVAAPI && p.Backend.Name != BackendQSV && p.Decoder == "" {
		args = append(args, "-pix_fmt", "yuv420p")
	}
	return args
}

func videoFilter(p Plan) string {
	if p.Decoder != "" {
		if p.Backend.Name == BackendQSV {
			var opts []string
			if p.Scale && p.Width > 0 && p.Height > 0 {
				opts = append(opts, fmt.Sprintf("w=%d:h=%d", p.Width, p.Height))
			}
			if p.convertOnGPU {
				opts = append(opts, "format=nv12")
			}
			if len(opts) == 0 {
				return ""
			}
			return "vpp_qsv=" + strings.Join(opts, ":")
		}
		if p.convertOnGPU {
			return "scale_cuda=format=nv12"
		}
		return ""
	}
	var parts []string
	if p.Scale && p.Width > 0 && p.Height > 0 {
		parts = append(parts, fmt.Sprintf("scale=%d:%d", p.Width, p.Height))
	}
	switch p.Backend.Name {
	case BackendVAAPI:
		parts = append(parts, "format=nv12", "hwupload")
	case BackendQSV:
		parts = append(parts, "format=nv12", "hwupload=extra_hw_frames=64")
	}
	return strings.Join(parts, ",")
}

// qualityCPUPreset picks the slower preset a download encodes with. SVT-AV1 numbers its
// presets, where lower is slower and better.
func qualityCPUPreset(encoder string) string {
	if strings.HasPrefix(encoder, "libsvtav1") {
		return "4"
	}
	return "slow"
}

func defaultEncoder(backend, codec string) string {
	switch backend {
	case BackendCPU:
		return "libx264"
	case BackendVAAPI:
		switch codec {
		case CodecHEVC:
			return "hevc_vaapi"
		case CodecAV1:
			return "av1_vaapi"
		default:
			return "h264_vaapi"
		}
	case BackendQSV:
		switch codec {
		case CodecHEVC:
			return "hevc_qsv"
		case CodecAV1:
			return "av1_qsv"
		default:
			return "h264_qsv"
		}
	default:
		switch codec {
		case CodecHEVC:
			return "hevc_nvenc"
		case CodecAV1:
			return "av1_nvenc"
		default:
			return "h264_nvenc"
		}
	}
}
