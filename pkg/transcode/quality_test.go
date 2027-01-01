package transcode

import (
	"strings"
	"testing"
)

func qualityTestHardware(freeMiB int) Hardware {
	nvenc := Backend{
		Name:        BackendNVENC,
		Label:       "NVENC",
		Encoders:    map[string]string{CodecH264: "h264_nvenc", CodecHEVC: "hevc_nvenc"},
		GPUIndex:    1,
		FreeVRAMMiB: freeMiB,
	}
	cpu := Backend{Name: BackendCPU, Label: "CPU (x264)", Encoders: map[string]string{CodecH264: "libx264", CodecX264: "libx264"}}
	software := Backend{Name: BackendCPU, Label: "CPU", Encoders: map[string]string{
		CodecH264: "libx264", CodecX264: "libx264", CodecHEVC: "libx265", CodecAV1: "libsvtav1",
	}}
	return Hardware{Preferred: nvenc, Available: []Backend{nvenc, cpu}, Software: software}
}

func TestQualityPlanIgnoresFreeVRAM(t *testing.T) {
	p := PlanForQuality(CodecHEVC, qualityTestHardware(400), Options{BitrateMbps: 40}, 7680, 3840, 60)
	if p.Unavailable || p.Scale || p.Width != 7680 || p.Height != 3840 {
		t.Errorf("quality HEVC 8K with 400 MiB free: %dx%d scale=%v unavailable=%v notes=%v",
			p.Width, p.Height, p.Scale, p.Unavailable, p.Notes)
	}
	if p.Backend.Name != BackendNVENC {
		t.Errorf("quality encode on a machine with NVENC should use it, got %q", p.Backend.Name)
	}
	if strings.Contains(strings.Join(p.Notes, " "), "VRAM") {
		t.Errorf("quality planning should not mention VRAM: %v", p.Notes)
	}
}

func TestQualityPlanStillScalesForCodecLimit(t *testing.T) {
	p := PlanForQuality(CodecH264, qualityTestHardware(400), Options{BitrateMbps: 20}, 7680, 3840, 60)
	if p.Backend.Name != BackendNVENC || p.Width != 4096 || p.Height != 2048 || !p.Scale {
		t.Errorf("quality H.264 8K on NVENC = %q %dx%d scale=%v, want 4096x2048", p.Backend.Name, p.Width, p.Height, p.Scale)
	}
}

func TestQualityPlanKeepsFrameRateAtFullSize(t *testing.T) {
	p := PlanForQuality(CodecHEVC, qualityTestHardware(400), Options{}, 8192, 8192, 60)
	if p.FPS != 0 {
		t.Errorf("quality should keep the source frame rate, got FPS %v", p.FPS)
	}
	if strings.Contains(strings.Join(p.Notes, " "), "30 fps") {
		t.Errorf("quality encode should not drop to 30 fps: %v", p.Notes)
	}
	if p.GOP != int(qualityGOPSeconds*60) {
		t.Errorf("quality GOP = %d, want %d", p.GOP, int(qualityGOPSeconds*60))
	}
}

func TestQualityPlanUsesCPUWhenHardwareLacksCodec(t *testing.T) {
	p := PlanForQuality(CodecAV1, qualityTestHardware(400), Options{BitrateMbps: 30}, 7680, 3840, 60)
	if p.Unavailable || p.Encoder != "libsvtav1" || p.Backend.Name != BackendCPU {
		t.Fatalf("quality AV1 without NVENC AV1: %q/%q unavailable=%v notes=%v",
			p.Backend.Name, p.Encoder, p.Unavailable, p.Notes)
	}
	if p.Scale || p.Width != 7680 || p.Height != 3840 {
		t.Errorf("CPU quality AV1 should keep 7680x3840, got %dx%d scale=%v", p.Width, p.Height, p.Scale)
	}
	if p.Label() != "AV1 (SVT-AV1)" {
		t.Errorf("label = %q, want AV1 (SVT-AV1)", p.Label())
	}
}

func TestQualityPlanCPUPresets(t *testing.T) {
	software := Backend{Name: BackendCPU, Label: "CPU", Encoders: map[string]string{
		CodecH264: "libx264", CodecX264: "libx264", CodecHEVC: "libx265", CodecAV1: "libsvtav1",
	}}
	hw := Hardware{Preferred: software, Available: []Backend{software}, Software: software}
	opts := Options{BitrateMbps: 20, AudioKbps: 128, Quality: true}
	cases := []struct {
		codec, encoder, want, unwanted string
	}{
		{CodecH264, "libx264", "-preset slow", ""},
		{CodecHEVC, "libx265", "-preset slow", ""},
		{CodecAV1, "libsvtav1", "-preset 4", "-maxrate"},
	}
	for _, c := range cases {
		p := PlanForQuality(c.codec, hw, opts, 3840, 1920, 30)
		args := strings.Join(DownloadArgs("ffmpeg", "/videos/scene.mp4", opts, p), " ")
		for _, want := range []string{"-c:v " + c.encoder, c.want, "-b:v 20000k", "pipe:1"} {
			if !strings.Contains(args, want) {
				t.Errorf("%s quality args missing %q: %s", c.codec, want, args)
			}
		}
		if c.unwanted != "" && strings.Contains(args, c.unwanted) {
			t.Errorf("%s quality args should not contain %q: %s", c.codec, c.unwanted, args)
		}
		if strings.Contains(args, "-re") || strings.Contains(args, "-readrate") {
			t.Errorf("%s quality args should not be paced: %s", c.codec, args)
		}
	}
}

func TestDownloadArgsUseNVENCQualitySettings(t *testing.T) {
	opts := Options{BitrateMbps: 40, AudioKbps: 192, Quality: true}
	plan := PlanForQuality(CodecHEVC, qualityTestHardware(0), opts, 3840, 2160, 60)
	args := strings.Join(DownloadArgs("ffmpeg", "/videos/scene.mp4", opts, plan), " ")
	for _, want := range []string{
		"-preset p7", "-tune hq", "-multipass fullres",
		"-b:v 40000k", "-maxrate 40000k", "-bufsize 80000k",
		"-b:a 192k", "-g 300",
		"-movflags +frag_keyframe+empty_moov+default_base_moof", "pipe:1",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("download args missing %q: %s", want, args)
		}
	}
	for _, unwanted := range []string{"-re", "-readrate"} {
		if strings.Contains(args, unwanted) {
			t.Errorf("download args should not contain %q: %s", unwanted, args)
		}
	}
}

func TestSoftwarePlanKeepsOutputAndClearsGPUDecode(t *testing.T) {
	hw := qualityTestHardware(400)
	p := PlanForQuality(CodecHEVC, hw, Options{Quality: true}, 7680, 3840, 60)
	p.Decoder = "hevc_cuvid"
	p.convertOnGPU = true
	p.gpuDecodeVRAMMiB = 2500

	fallback, ok := p.SoftwarePlan(hw)
	if !ok {
		t.Fatal("a CPU HEVC encoder should be available as a fallback")
	}
	if fallback.Encoder != "libx265" || fallback.Backend.Name != BackendCPU {
		t.Errorf("fallback = %q on %q, want libx265 on CPU", fallback.Encoder, fallback.Backend.Name)
	}
	if fallback.Width != p.Width || fallback.Height != p.Height || fallback.FPS != p.FPS || fallback.GOP != p.GOP {
		t.Errorf("fallback output differs: %dx%d fps %v gop %d, want %dx%d fps %v gop %d",
			fallback.Width, fallback.Height, fallback.FPS, fallback.GOP, p.Width, p.Height, p.FPS, p.GOP)
	}
	if fallback.Decoder != "" || fallback.convertOnGPU || fallback.gpuDecodeVRAMMiB != 0 {
		t.Errorf("fallback still decodes on the GPU: decoder %q convert %v vram %d",
			fallback.Decoder, fallback.convertOnGPU, fallback.gpuDecodeVRAMMiB)
	}

	cpu := PlanForQuality(CodecX264, hw, Options{Quality: true}, 3840, 1920, 60)
	if _, ok := cpu.SoftwarePlan(hw); ok {
		t.Error("a plan that already encodes on the CPU needs no software fallback")
	}
}

func TestSoftwarePlanNeedsACPUEncoderForTheCodec(t *testing.T) {
	hw := Hardware{Preferred: qualityTestHardware(400).Preferred, Available: []Backend{qualityTestHardware(400).Preferred}}
	if _, ok := hw.softwareBackend(CodecAV1); ok {
		t.Error("no software encoders were set, so AV1 has no CPU fallback")
	}
	if _, ok := hw.softwareBackend(CodecH264); ok {
		t.Error("no CPU backend was set, so H.264 has no CPU fallback")
	}
}
