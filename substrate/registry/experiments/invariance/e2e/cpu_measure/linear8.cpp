// Y = X W^T with 8-bit weights and inputs on the AMX matrix unit.
// Inputs and weights are scaled per chunk of 256 columns, so one large value costs precision only inside its own chunk.
// Shapes: the number of outputs must be a multiple of 32, the number of inputs a multiple of 64.
#include <immintrin.h>
#include <omp.h>
#include <sys/syscall.h>
#include <unistd.h>

#include <algorithm>
#include <cstdint>
#include <cstdlib>
#include <cstring>

namespace {
constexpr long kChunk = 256;
constexpr int kRequestPermission = 0x1023, kTileData = 18;  // arch_prctl: ask Linux for the tile registers

struct alignas(64) TileConfig {
  uint8_t palette = 1, start = 0, reserved[14] = {0};
  uint16_t bytes[16] = {0};
  uint8_t rows[16] = {0};
};

void configure_tiles() {
  TileConfig c;
  for (int i = 0; i < 8; i++) {
    c.bytes[i] = 64;
    c.rows[i] = 16;
  }
  _tile_loadconfig(&c);
}

__m512 load_bf16(const uint16_t* p) {
  return _mm512_castsi512_ps(_mm512_slli_epi32(_mm512_cvtepu16_epi32(_mm256_loadu_si256((const __m256i*)p)), 16));
}

float scale_of(__m512 largest) {
  float a = _mm512_reduce_max_ps(largest);
  return a > 0 ? a / 127 : 1;
}
}  // namespace

extern "C" {

// Returns 1 if this CPU and kernel let the process use the 8-bit tiles.
int linear8_available() {
  __builtin_cpu_init();
  return __builtin_cpu_supports("amx-int8") && __builtin_cpu_supports("avx512bw") && syscall(SYS_arch_prctl, kRequestPermission, kTileData) == 0;
}

// Decodes one row range of an NVFP4 matrix. w: rows x bytes, two 4-bit values per byte, low half first. s: rows x (bytes / 8) scales in
// bfloat16, one per 16 values. y: rows x (2 bytes) in bfloat16.
void nvfp4_decode(const uint8_t* w, const uint16_t* s, long rows, long bytes, uint16_t* y) {
  static const float kValues[16] = {0, .5, 1, 1.5, 2, 3, 4, 6, -0.f, -.5, -1, -1.5, -2, -3, -4, -6};
  const __m512 table = _mm512_loadu_ps(kValues);
  const __m128i low = _mm_set1_epi8(15);
  for (long r = 0; r < rows; r++) {
    for (long k = 0; k < bytes; k += 8) {
      const __m128i b = _mm_loadl_epi64((const __m128i*)(w + r * bytes + k));
      const __m128i each = _mm_unpacklo_epi8(_mm_and_si128(b, low), _mm_and_si128(_mm_srli_epi16(b, 4), low));
      const uint32_t bits = (uint32_t)s[r * (bytes / 8) + k / 8] << 16;
      float scale;
      memcpy(&scale, &bits, 4);
      const __m512 v = _mm512_mul_ps(_mm512_permutexvar_ps(_mm512_cvtepu8_epi32(each), table), _mm512_set1_ps(scale));
      _mm256_storeu_si256((__m256i*)(y + r * 2 * bytes + 2 * k), (__m256i)_mm512_cvtneps_pbh(v));
    }
  }
}

// w: outputs x inputs in bfloat16. q: the same number of bytes, in blocks of 16 outputs. s: outputs x chunks.
void linear8_pack(const uint16_t* w, long outputs, long inputs, int8_t* q, float* s, int threads) {
  const long chunks = (inputs + kChunk - 1) / kChunk;
#pragma omp parallel for num_threads(threads)
  for (long b = 0; b < outputs / 16; b++) {
    int8_t* block = q + b * 16 * inputs;
    for (long o = 0; o < 16; o++) {
      const uint16_t* row = w + (b * 16 + o) * inputs;
      for (long c = 0; c < chunks; c++) {
        const long from = c * kChunk, to = std::min(inputs, from + kChunk);
        __m512 largest = _mm512_setzero_ps();
        for (long k = from; k < to; k += 16) largest = _mm512_max_ps(largest, _mm512_abs_ps(load_bf16(row + k)));
        const float a = scale_of(largest);
        s[(b * chunks + c) * 16 + o] = a;
        for (long k = from; k < to; k += 16) {
          alignas(64) int32_t t[16];
          _mm512_store_si512(t, _mm512_cvtps_epi32(_mm512_div_ps(load_bf16(row + k), _mm512_set1_ps(a))));
          for (int j = 0; j < 16; j++) block[((k + j) / 4) * 64 + o * 4 + (k + j) % 4] = (int8_t)t[j];
        }
      }
    }
  }
}

// x: n x inputs. y: n x outputs, overwritten.
void linear8_multiply(const float* x, long n, long inputs, const int8_t* q, const float* s, long outputs, float* y, int threads) {
  const long chunks = (inputs + kChunk - 1) / kChunk, padded = (n + 31) / 32 * 32;
  int8_t* xq = (int8_t*)aligned_alloc(64, padded * inputs);
  float* xs = (float*)aligned_alloc(64, (padded * chunks * sizeof(float) + 63) / 64 * 64);
#pragma omp parallel num_threads(threads)
  {
    configure_tiles();
#pragma omp for schedule(static)
    for (long i = 0; i < padded; i++) {
      if (i >= n) {
        memset(xq + i * inputs, 0, inputs);
        std::fill(xs + i * chunks, xs + (i + 1) * chunks, 0.f);
        continue;
      }
      for (long c = 0; c < chunks; c++) {
        const long from = c * kChunk, to = std::min(inputs, from + kChunk);
        const float* row = x + i * inputs;
        __m512 largest = _mm512_setzero_ps();
        for (long k = from; k < to; k += 16) largest = _mm512_max_ps(largest, _mm512_abs_ps(_mm512_loadu_ps(row + k)));
        const float a = scale_of(largest);
        xs[i * chunks + c] = a;
        const __m512 inverse = _mm512_set1_ps(1 / a);
        for (long k = from; k < to; k += 16)
          _mm_storeu_si128((__m128i*)(xq + i * inputs + k), _mm512_cvtsepi32_epi8(_mm512_cvtps_epi32(_mm512_mul_ps(_mm512_loadu_ps(row + k), inverse))));
      }
    }
    alignas(64) int32_t tile[4][256];
    alignas(64) float sum[32][32];
    // Each task multiplies all inputs by 32 outputs, whose weights stay in the core's cache.
#pragma omp for schedule(dynamic, 4)
    for (long p = 0; p < outputs / 32; p++) {
      const int8_t *q0 = q + p * 32 * inputs, *q1 = q0 + 16 * inputs;
      const float *s0 = s + p * 32 * chunks, *s1 = s0 + 16 * chunks;
      for (long i = 0; i < padded; i += 32) {
        memset(sum, 0, sizeof sum);
        const int8_t *x0 = xq + i * inputs, *x1 = x0 + 16 * inputs;
        for (long c = 0; c < chunks; c++) {
          const long from = c * kChunk, to = std::min(inputs, from + kChunk);
          _tile_zero(0);
          _tile_zero(1);
          _tile_zero(2);
          _tile_zero(3);
          for (long k = from; k < to; k += 64) {
            _tile_loadd(6, q0 + k * 16, 64);
            _tile_loadd(7, q1 + k * 16, 64);
            _tile_loadd(4, x0 + k, inputs);
            _tile_loadd(5, x1 + k, inputs);
            _tile_dpbssd(0, 4, 6);
            _tile_dpbssd(1, 4, 7);
            _tile_dpbssd(2, 5, 6);
            _tile_dpbssd(3, 5, 7);
          }
          _tile_stored(0, tile[0], 64);
          _tile_stored(1, tile[1], 64);
          _tile_stored(2, tile[2], 64);
          _tile_stored(3, tile[3], 64);
          const __m512 a0 = _mm512_loadu_ps(s0 + c * 16), a1 = _mm512_loadu_ps(s1 + c * 16);
          for (int r = 0; r < 32; r++) {
            const __m512 v = _mm512_set1_ps(xs[(i + r) * chunks + c]);
            const int half = r / 16 * 2, at = r % 16 * 16;
            _mm512_store_ps(sum[r], _mm512_fmadd_ps(_mm512_cvtepi32_ps(_mm512_load_si512(tile[half] + at)), _mm512_mul_ps(v, a0), _mm512_load_ps(sum[r])));
            _mm512_store_ps(sum[r] + 16, _mm512_fmadd_ps(_mm512_cvtepi32_ps(_mm512_load_si512(tile[half + 1] + at)), _mm512_mul_ps(v, a1), _mm512_load_ps(sum[r] + 16)));
          }
        }
        for (int r = 0; r < 32 && i + r < n; r++) memcpy(y + (i + r) * outputs + p * 32, sum[r], sizeof sum[r]);
      }
    }
    _tile_release();
  }
  free(xq);
  free(xs);
}
}
