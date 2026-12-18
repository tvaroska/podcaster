package tts

import "testing"

func TestMockReportsDuration(t *testing.T) {
	eng := &MockEngine{}
	res, err := eng.Synthesize(t.Context(), "Good morning. Duration check.", "mock")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	if res.DurationSeconds < 1.0 || res.DurationSeconds > 2.5 {
		t.Fatalf("duration %v, want ~1.57s fixture", res.DurationSeconds)
	}
}

func TestMP3DurationFixture(t *testing.T) {
	d := MP3DurationSeconds(embeddedBeep)
	if d < 1.0 || d > 2.5 {
		t.Fatalf("parsed duration %v", d)
	}
}

func buildSyntheticXingMP3(verBits, chBits byte, crcProtected bool, xingOffset int, frames uint32) []byte {
	// MPEG Layer III frame header:
	// byte0: 0xff
	// byte1: 0xe0 | (verBits<<3) | (0x01<<1) [layer 3] | protectionBit (1=no CRC, 0=CRC)
	// byte2: (brIdx=9)<<4 | (srIdx=1)<<2  (MPEG-1: 128kbps/48kHz; MPEG-2: 80kbps/24kHz)
	// byte3: chBits<<6
	prot := byte(1)
	if crcProtected {
		prot = 0
	}
	buf := make([]byte, xingOffset+64)
	buf[0] = 0xff
	buf[1] = 0xe0 | (verBits << 3) | (0x01 << 1) | prot
	buf[2] = (9 << 4) | (1 << 2)
	buf[3] = chBits << 6
	copy(buf[xingOffset:xingOffset+4], "Xing")
	buf[xingOffset+7] = 0x01 // frames flag set
	buf[xingOffset+8] = byte(frames >> 24)
	buf[xingOffset+9] = byte(frames >> 16)
	buf[xingOffset+10] = byte(frames >> 8)
	buf[xingOffset+11] = byte(frames)
	return buf
}

func TestMP3DurationMPEG2AndCRCXingOffsets(t *testing.T) {
	cases := []struct {
		name    string
		verBits byte // 3=MPEG1, 2=MPEG2
		chBits  byte // 3=mono, 0=stereo
		crc     bool
		xingOff int
		frames  uint32
		wantDur float64
	}{
		// MPEG-2 mono (24kHz, 576 samples/frame): side=9, no CRC -> offset 4+9=13
		{name: "mpeg2_mono", verBits: 2, chBits: 3, crc: false, xingOff: 4 + 9, frames: 1000, wantDur: 1000 * 576.0 / 24000.0},
		// MPEG-2 stereo (24kHz, 576 samples/frame): side=17, no CRC -> offset 4+17=21
		{name: "mpeg2_stereo", verBits: 2, chBits: 0, crc: false, xingOff: 4 + 17, frames: 1000, wantDur: 1000 * 576.0 / 24000.0},
		// MPEG-2 mono with 16-bit CRC: offset 4+2+9=15
		{name: "mpeg2_mono_crc", verBits: 2, chBits: 3, crc: true, xingOff: 4 + 2 + 9, frames: 500, wantDur: 500 * 576.0 / 24000.0},
		// MPEG-1 stereo with 16-bit CRC (48kHz, 1152 samples/frame): offset 4+2+32=38
		{name: "mpeg1_stereo_crc", verBits: 3, chBits: 0, crc: true, xingOff: 4 + 2 + 32, frames: 500, wantDur: 500 * 1152.0 / 48000.0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mp3 := buildSyntheticXingMP3(tc.verBits, tc.chBits, tc.crc, tc.xingOff, tc.frames)
			got := MP3DurationSeconds(mp3)
			diff := got - tc.wantDur
			if diff < 0 {
				diff = -diff
			}
			if diff > 0.01 {
				t.Fatalf("MP3DurationSeconds = %.4f, want %.4f", got, tc.wantDur)
			}
		})
	}
}
