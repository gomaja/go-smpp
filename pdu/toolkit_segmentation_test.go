package pdu

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-sms/encoding/gsm7"
	"github.com/gomaja/go-sms/encoding/tpdu"
	"github.com/stretchr/testify/require"
)

type testReferences struct {
	value  uint16
	widths []ReferenceWidth
}

func (r *testReferences) Next(width ReferenceWidth) uint16 {
	r.widths = append(r.widths, width)
	return r.value
}

func TestToolkitBinaryBoundaries(t *testing.T) {
	for _, tc := range []struct {
		width            ReferenceWidth
		first, next, max int
	}{{ReferenceWidth8Bit, 132, 134, 34168}, {ReferenceWidth16Bit, 131, 133, 33913}} {
		for _, n := range []int{137, 138, tc.first + tc.next, tc.max, tc.max + 1} {
			t.Run(fmt.Sprintf("%d/%d", tc.width, n), func(t *testing.T) {
				var m ShortMessage
				require.NoError(t, m.SetUDH(UDH{{ID: 0x70}}))
				src := bytes.Repeat([]byte{0x9d}, n)
				require.NoError(t, m.SetLongMessageDataWithEncoding(src, data.FromDataCoding(0xf6)))
				require.Equal(t, n > 137, m.ShouldSplit())
				refs := &testReferences{value: 0xabcd}
				opts := SplitOptions{ReferenceWidth: tc.width, References: refs}
				plan, planErr := m.PlanSegments(opts)
				require.Empty(t, refs.widths)
				parts, err := m.SplitWithOptions(opts)
				if n > tc.max {
					require.ErrorContains(t, planErr, "maximum is 255")
					require.ErrorContains(t, err, "maximum is 255")
					require.Nil(t, parts)
					require.Empty(t, refs.widths)
					return
				}
				require.NoError(t, planErr)
				require.NoError(t, err)
				if n == 137 {
					require.Same(t, &m, parts[0])
					require.Equal(t, SegmentPlan{Count: 1, FirstCapacity: 137}, plan)
					require.Empty(t, refs.widths)
					return
				}
				count := 1 + (n-tc.first+tc.next-1)/tc.next
				require.Len(t, parts, count)
				require.Equal(t, SegmentPlan{Count: count, ReferenceWidth: tc.width, FirstCapacity: tc.first, ContinuationCapacity: tc.next}, plan)
				require.Equal(t, []ReferenceWidth{tc.width}, refs.widths)
				for i, part := range parts {
					want := []byte{5, 0, 3, 0xcd, byte(count), byte(i + 1)}
					if tc.width == ReferenceWidth16Bit {
						want = []byte{6, 8, 4, 0xab, 0xcd, byte(count), byte(i + 1)}
					}
					limit := tc.next
					if i == 0 {
						limit = tc.first
						want[0] += 2
						want = append(want, 0x70, 0)
					}
					header, err := part.UDH().MarshalBinary()
					require.NoError(t, err)
					require.Equal(t, want, header)
					require.Equal(t, byte(0xf6), part.Encoding().DataCoding())
					k := min(limit, len(src))
					require.Equal(t, src[:k], part.messageData)
					src = src[k:]
				}
				require.Empty(t, src)
			})
		}
	}
}

func TestToolkitDifferential(t *testing.T) {
	for _, wide := range []bool{false, true} {
		for _, tc := range []struct {
			name  string
			id    byte
			enc   data.Encoding
			dcs   tpdu.DCS
			input []byte
		}{
			// TS 31.115 §4.1 restricts CPI/RPI (0x70/0x71) to uncompressed 8-bit data;
			// use 0x72 for non-8-bit alphabets to compare first-segment toolkit placement.
			{"binary", 0x71, data.BINARY8BIT1, 4, bytes.Repeat([]byte{0xfe, 0x81}, 200)},
			{"gsm", 0x72, data.GSM7BIT, 0, bytes.Repeat([]byte{'A'}, 400)},
			{"utf16", 0x72, data.UCS2, 8, bytes.Repeat([]byte{0, 'A'}, 200)},
		} {
			t.Run(fmt.Sprintf("%s/wide=%t", tc.name, wide), func(t *testing.T) {
				width := ReferenceWidth8Bit
				var options []tpdu.SegmentationOption
				if wide {
					width = ReferenceWidth16Bit
					options = append(options, tpdu.With16BitConcatRef)
				}
				// Place a two-unit character across each of the first two boundaries.
				if tc.dcs == 0 {
					offsets := []int{149, 301}
					if wide {
						offsets = []int{148, 299}
					}
					for _, off := range offsets {
						copy(tc.input[off:], []byte{0x1b, 0x65})
					}
				}
				if tc.dcs == 8 {
					offsets := []int{130, 262}
					if wide {
						offsets = []int{128, 258}
					}
					for _, off := range offsets {
						copy(tc.input[off:], []byte{0xd8, 0x3d, 0xde, 0x01})
					}
				}
				template, err := tpdu.NewDeliver(tc.dcs, tpdu.WithUDH(tpdu.UserDataHeader{{ID: tc.id}}))
				require.NoError(t, err)
				want, err := template.Segment(tc.input, options...)
				require.NoError(t, err)
				var m ShortMessage
				require.NoError(t, m.SetUDH(UDH{{ID: tc.id}}))
				require.NoError(t, m.SetLongMessageDataWithEncoding(tc.input, tc.enc))
				parts, err := m.SplitWithOptions(SplitOptions{ReferenceWidth: width, References: &testReferences{value: 1}})
				require.NoError(t, err)
				require.Len(t, parts, len(want))
				for i, part := range parts {
					expected, err := want[i].UDH.MarshalBinary()
					require.NoError(t, err)
					actual, err := part.UDH().MarshalBinary()
					require.NoError(t, err)
					require.Equal(t, append(expected, want[i].UD...), append(actual, part.messageData...))
				}
			})
		}
	}
}

func TestToolkitAllIDsAndOctetAlphabets(t *testing.T) {
	for id := byte(0x70); id <= 0x7f; id++ {
		for _, enc := range []data.Encoding{data.ASCII, data.LATIN1, data.CYRILLIC, data.HEBREW, data.BINARY8BIT2} {
			var m ShortMessage
			require.NoError(t, m.SetUDH(UDH{{ID: id}}))
			require.NoError(t, m.SetLongMessageDataWithEncoding(bytes.Repeat([]byte{'a'}, 266), enc))
			parts, err := m.Split()
			require.NoError(t, err)
			require.Len(t, parts, 2)
			require.Equal(t, UDH{{ID: id}}, parts[0].UDH()[1:])
			require.Len(t, parts[1].UDH(), 1)
			require.Len(t, parts[0].messageData, 132)
			require.Len(t, parts[1].messageData, 134)
		}
	}
}

func TestToolkitMixedNationalLanguage(t *testing.T) {
	for _, packed := range []bool{false, true} {
		enc, err := data.NewGSM7(data.GSM7Options{Packed: packed, SingleShift: 1, LockingShift: 1})
		require.NoError(t, err)
		var m ShortMessage
		ports := rawPortHeader()[0]
		require.NoError(t, m.SetUDH(UDH{{ID: 0x70}, ports, {ID: 0x7f}}))
		text := strings.Repeat("Ğ^A", 100)
		require.NoError(t, m.SetLongMessageWithEnc(text, enc))
		parts, err := m.Split()
		require.NoError(t, err)
		require.Greater(t, len(parts), 2)
		var joined strings.Builder
		for i, part := range parts {
			want := UDH{ports, {ID: 0x24, Data: []byte{1}}, {ID: 0x25, Data: []byte{1}}}
			if i == 0 {
				want = m.UDH()
			}
			require.Equal(t, want, part.UDH()[1:])
			b := NewBuffer(nil)
			require.NoError(t, part.Marshal(b))
			var got ShortMessage
			require.NoError(t, got.Unmarshal(b, true))
			decoded, err := got.GetMessageWithEncoding(enc)
			require.NoError(t, err)
			joined.WriteString(decoded)
		}
		require.Equal(t, text, joined.String())
	}
}

func TestToolkitPackedLookahead(t *testing.T) {
	// 149 CRs fit the first layout. The remaining 153 would overflow the
	// continuation layout after CR doubling. The first cut must move back.
	var m ShortMessage
	require.NoError(t, m.SetUDH(UDH{{ID: 0x70}}))
	require.NoError(t, m.SetLongMessageWithEnc(strings.Repeat("\r", 302), data.GSM7BITPACKED))
	parts, err := m.Split()
	require.NoError(t, err)
	require.Len(t, parts, 3)
	for i, n := range []int{148, 152, 2} {
		fill := []int{6, 1, 1}[i]
		want := bytes.Repeat([]byte{'\r'}, n)
		packed, err := gsm7.Pack7BitCR(want, fill)
		require.NoError(t, err)
		require.Equal(t, packed, parts[i].messageData)
		require.Equal(t, want, gsm7.Unpack7BitCR(packed, fill))
		require.LessOrEqual(t, len(packed)+parts[i].headerLength(), 140)
	}
}

func TestToolkitResponseUserData(t *testing.T) {
	for _, raw := range [][]byte{nil, {0}, {2, 0x71, 0, 1, 2}, {2, 0x71, 1}, {4, 0x71}, make([]byte, 159), make([]byte, 160)} {
		wantHeader, wantPayload, wantErr := tpdu.ParseUserDataAssumingHeader(raw)
		got, payload, err := ParseToolkitResponseUserData(raw)
		if wantErr != nil {
			require.Error(t, err)
			require.Nil(t, got)
			require.Nil(t, payload)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, udhFromSMS(wantHeader), got)
		require.Equal(t, []byte(wantPayload), payload)
	}
}

func FuzzToolkitSegmentation(f *testing.F) {
	for _, n := range []int{0, 137, 138, 264, 266, 34168, 34169, 33913, 33914} {
		f.Add(bytes.Repeat([]byte{0x5a}, n), byte(0x70), n == 264 || n == 33913 || n == 33914, false)
	}
	f.Add(bytes.Repeat([]byte{1}, 512), byte(0x7f), true, true)
	f.Fuzz(func(t *testing.T, input []byte, id byte, wide, ports bool) {
		if len(input) > 65536 {
			return
		}
		id = 0x70 | id&15
		header := UDH{{ID: id}}
		single, first, next := 137, 132, 134
		opts := SplitOptions{ReferenceWidth: ReferenceWidth8Bit, References: &testReferences{value: 7}}
		if wide {
			opts.ReferenceWidth = ReferenceWidth16Bit
			first--
			next--
		}
		if ports {
			header = append(header, rawPortHeader()...)
			single -= 6
			first -= 6
			next -= 6
		}
		var m ShortMessage
		require.NoError(t, m.SetUDH(header))
		require.NoError(t, m.SetLongMessageDataWithEncoding(input, data.BINARY8BIT2))
		parts, err := m.SplitWithOptions(opts)
		if len(input) > first+254*next {
			require.Error(t, err)
			require.Nil(t, parts)
			return
		}
		require.NoError(t, err)
		if len(input) <= single {
			require.Len(t, parts, 1)
			require.Same(t, &m, parts[0])
			return
		}
		require.Len(t, parts, 1+(len(input)-first+next-1)/next)
		for i, part := range parts {
			total, seq, ref, ok := part.UDH().GetConcatInfo()
			if !ok || int(total) != len(parts) || int(seq) != i+1 || ref != 7 {
				t.Fatalf("bad concatenation IE on part %d", i)
			}
			want, limit := header[1:], next
			if i == 0 {
				want, limit = header, first
			}
			require.Equal(t, want, part.UDH()[1:])
			n := min(limit, len(input))
			if !bytes.Equal(part.messageData, input[:n]) || part.ShouldSplit() {
				t.Fatalf("invalid payload on part %d", i)
			}
			input = input[n:]
		}
		require.Empty(t, input)
	})
}
