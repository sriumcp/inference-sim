package score

// NumpyLegacy reproduces numpy's legacy RandomState stream (MT19937) for the one draw the
// InferenceX client makes: np.random.seed(seed) then randint(low, high, size) for the inputs
// and again for the outputs (benchmark_serving.py sample_random_requests). numpy's legacy
// streams are frozen (NEP 19), so this is exact:
//   - seeding: mt19937_seed (numpy/random/src/mt19937/mt19937.c), the reference init_genrand;
//   - randint: _bounded_integers _rand_int64 with use_masked=True, which for a range below 2^32
//     draws 32-bit words, masks them to the smallest 2^k-1 covering the range, and rejects any
//     above it (buffered_bounded_masked_uint32); a range of 0 draws nothing.
type NumpyLegacy struct {
	mt  [624]uint32
	pos int
}

// NewNumpyLegacy is np.random.seed(seed).
func NewNumpyLegacy(seed uint32) *NumpyLegacy {
	r := &NumpyLegacy{pos: 624}
	r.mt[0] = seed
	for i := 1; i < 624; i++ {
		r.mt[i] = 1812433253*(r.mt[i-1]^(r.mt[i-1]>>30)) + uint32(i)
	}
	return r
}

func (r *NumpyLegacy) next32() uint32 {
	const upper, lower, matrixA = 0x80000000, 0x7fffffff, 0x9908b0df
	if r.pos >= 624 {
		for i := 0; i < 624; i++ {
			y := (r.mt[i] & upper) | (r.mt[(i+1)%624] & lower)
			v := r.mt[(i+397)%624] ^ (y >> 1)
			if y&1 != 0 {
				v ^= matrixA
			}
			r.mt[i] = v
		}
		r.pos = 0
	}
	y := r.mt[r.pos]
	r.pos++
	y ^= y >> 11
	y ^= (y << 7) & 0x9d2c5680
	y ^= (y << 15) & 0xefc60000
	y ^= y >> 18
	return y
}

// Randint is one draw of randint(low, high): an integer in [low, high). The range must be
// below 2^32 (every client length is).
func (r *NumpyLegacy) Randint(low, high int64) int64 {
	rng := uint64(high - 1 - low)
	if rng == 0 {
		return low
	}
	if rng > 0xFFFFFFFF {
		panic("score: NumpyLegacy.Randint supports ranges below 2^32")
	}
	mask := uint32(rng)
	for _, s := range []uint{1, 2, 4, 8, 16} {
		mask |= mask >> s
	}
	for {
		if v := r.next32() & mask; uint64(v) <= rng {
			return low + int64(v)
		}
	}
}
