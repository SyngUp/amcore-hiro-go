package spatial

const (
	subbands  = 64
	slots     = Samples / subbands
	maxInputs = 7
)

// Each entry is the first QMF subband of a parameter band (table 54).
var bandStarts = [...][]int{
	{0},
	{0, 3, 14},
	{0, 1, 3, 9, 23},
	{0, 1, 2, 4, 8, 14, 23},
	{0, 1, 2, 3, 5, 7, 9, 14, 23},
	{0, 1, 2, 3, 4, 6, 8, 11, 14, 18, 23, 35},
	{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 11, 14, 18, 23, 35},
	{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 14, 16, 18, 20, 23, 26, 30, 35, 41, 48},
}

// Expanding once per data point, before interpolation, also handles changes
// of parameter-band resolution between successive frames.
type matrix [maxInputs][subbands]float32
type parameters [MaxObjects][2]matrix

func parseJOC(b bits, m *Metadata, p *parameters) error {
	m.Downmix = b.read(3)
	if m.Downmix > 4 {
		return unsupported("reserved downmix index %d", m.Downmix)
	}
	m.Inputs = [...]int{5, 7, 7, 5, 7}[m.Downmix]
	m.Rows = b.read(6) + 1
	if m.Rows > MaxObjects {
		return invalid("JOC row count %d", m.Rows)
	}
	if ext := b.read(3); ext != 0 {
		return unsupported("JOC extension %d", ext)
	}
	x, y := b.read(3), b.read(5)
	// Use the normalized mantissa convention shared by joc-core and
	// OpenJOC. The printed parentheses and range in 6.3.3.2 differ.
	m.ClipGain = float32((32+y)<<x) / 512
	m.Sequence = b.read(10)
	var starts [MaxObjects][]int
	for i := range m.Rows {
		if !b.flag() {
			continue
		}
		r := &m.Row[i]
		starts[i] = bandStarts[b.read(3)]
		r.Bands = len(starts[i])
		r.Sparse, r.Fine, r.Steep = b.flag(), b.flag(), b.flag()
		r.Points = b.read(1) + 1
		if r.Steep {
			for j := range r.Points {
				r.Offset[j] = b.read(5) + 1
				if r.Offset[j] > slots || j > 0 && r.Offset[j] <= r.Offset[j-1] {
					return invalid("row %d: invalid steep offset %d", i, r.Offset[j])
				}
			}
		}
	}
	for i := range m.Rows {
		r := &m.Row[i]
		for j := range r.Points {
			var dst *matrix
			if p != nil {
				dst = &p[i][j]
			}
			if err := readMatrix(&b, r, starts[i], m.Inputs, dst); err != nil {
				return err
			}
		}
	}
	return b.padding()
}

// Read a whole row even for metadata-only inspection. A bad Huffman word
// must not leave the parser pointing at the next object or outside the payload.
func readMatrix(b *bits, r *Row, starts []int, inputs int, dst *matrix) error {
	n, scale, tree := 96, float32(820.0/4096), denseCoarse
	if r.Fine {
		n, scale, tree = 192, scale/2, denseFine
	}
	seed := n / 2
	cols := inputs
	var channel [23]int
	if r.Sparse {
		idx := index5
		if inputs == 7 {
			idx = index7
		}
		channel[0] = b.read(3)
		if channel[0] >= inputs {
			return invalid("sparse channel %d for %d inputs", channel[0], inputs)
		}
		for k := 1; k < r.Bands; k++ {
			channel[k] = (channel[k-1] + b.symbol(idx)) % inputs
		}
		tree = sparseCoarse
		if r.Fine {
			tree = sparseFine
		}
		// A sparse vector has one continuous coefficient predictor. Only its
		// selected input contributes, including when the index changes bands.
		seed = n * 50 / 96
		cols = 1
		if dst != nil {
			*dst = matrix{}
		}
	}
	for ch := range cols {
		q := seed
		for k, first := range starts {
			q += b.symbol(tree)
			if b.bad {
				return invalid("truncated JOC coefficient at bit %d", b.pos)
			}
			if q >= n {
				q -= n
			}
			if dst == nil {
				continue
			}
			input := ch
			if r.Sparse {
				input = channel[k]
			}
			end := subbands
			if k+1 < len(starts) {
				end = starts[k+1]
			}
			v := float32(q-n/2) * scale
			for sb := first; sb < end; sb++ {
				dst[input][sb] = v
			}
		}
	}
	return nil
}

func (b *bits) symbol(tree [][2]int16) int {
	n := 0
	for {
		if b.pos >= b.end || b.bad {
			b.bad = true
			return 0
		}
		bit := (b.data[b.pos>>3] >> uint(7-(b.pos&7))) & 1
		b.pos++
		n = int(tree[n][bit])
		if n < 0 {
			return -n - 1
		}
	}
}
