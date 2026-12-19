//go:build !blis_nomemo

package memo

// On is whether this package's memos answer repeated work from what they remember. Every memo
// here is exact, so a build with -tags blis_nomemo, where On is false, gives the same Results;
// the byte gate's memos-off job and this package's tests compare the two builds.
const On = true
