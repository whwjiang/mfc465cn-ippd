package brother

import (
	"bytes"
	"testing"
)

func TestDecompressM06(t *testing.T) {
	tests := []struct {
		name string
		src  []byte
		want []byte
	}{
		{
			name: "literal",
			src:  []byte{0x03, 0x11, 0x22, 0x33, 0x44},
			want: []byte{0x11, 0x22, 0x33, 0x44},
		},
		{
			name: "repeat1",
			// patLen=1 (0x00), rep=5 ((4<<2)|0x80 = 0x90)
			src:  []byte{0x90, 0xAA},
			want: []byte{0xAA, 0xAA, 0xAA, 0xAA, 0xAA},
		},
		{
			name: "repeat2",
			// patLen=2 (0x01), rep=3 ((2<<2)|0x81 = 0x89)
			src:  []byte{0x89, 0xDE, 0xAD},
			want: []byte{0xDE, 0xAD, 0xDE, 0xAD, 0xDE, 0xAD},
		},
		{
			name: "repeat4_max",
			// patLen=4 (0x03), rep=32 ((31<<2)|0x83 = 0xFF) -> 128 bytes
			src:  []byte{0xFF, 0x01, 0x02, 0x03, 0x04},
			want: bytes.Repeat([]byte{0x01, 0x02, 0x03, 0x04}, 32),
		},
		{
			name: "mixed",
			src:  []byte{0x01, 0xCA, 0xFE, 0x84, 0x00, 0x00, 0xFF},
			want: []byte{0xCA, 0xFE, 0x00, 0x00, 0xFF},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecompressM06(tc.src, len(tc.want))
			if err != nil {
				t.Fatalf("DecompressM06 error: %v", err)
			}
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("got %x, want %x", got, tc.want)
			}
		})
	}
}
