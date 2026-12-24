package core

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// EncodeVector encodes a 1D float32 slice as little-endian bytes, producing
// byte-for-byte identical BLOBs to numpy's `np.asarray(vec, dtype="<f4").tobytes()`.
func EncodeVector(vec []float32) ([]byte, error) {
	if len(vec) == 0 {
		return nil, errors.New("vector must be non-empty")
	}
	buf := make([]byte, len(vec)*4)
	for i, v := range vec {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	return buf, nil
}

// DecodeVector decodes a little-endian float32 BLOB into a float32 slice.
func DecodeVector(blob []byte) ([]float32, error) {
	if len(blob) == 0 {
		return nil, errors.New("vector blob must be non-empty")
	}
	if len(blob)%4 != 0 {
		return nil, fmt.Errorf("vector blob length %d is not a multiple of 4", len(blob))
	}
	dim := len(blob) / 4
	out := make([]float32, dim)
	for i := range dim {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(blob[i*4:]))
	}
	return out, nil
}

// DecodeVectorDim decodes a little-endian float32 BLOB and validates expectedDim
// when expectedDim > 0.
func DecodeVectorDim(blob []byte, expectedDim int) ([]float32, error) {
	vec, err := DecodeVector(blob)
	if err != nil {
		return nil, err
	}
	if expectedDim > 0 && len(vec) != expectedDim {
		return nil, fmt.Errorf("vector dim mismatch: got %d, expected %d", len(vec), expectedDim)
	}
	return vec, nil
}

// L2Norm returns the Euclidean norm of vec computed in float64 precision.
func L2Norm(vec []float32) float64 {
	var sum float64
	for _, v := range vec {
		fv := float64(v)
		sum += fv * fv
	}
	return math.Sqrt(sum)
}

// Normalize returns an L2-normalized copy of vec. A zero vector is returned as zeros.
func Normalize(vec []float32) []float32 {
	out := make([]float32, len(vec))
	copy(out, vec)
	NormalizeInPlace(out)
	return out
}

// NormalizeInPlace L2-normalizes vec in place. A zero vector is left unchanged.
func NormalizeInPlace(vec []float32) {
	norm := L2Norm(vec)
	if norm == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
		return
	}
	inv := float32(1.0 / norm)
	for i := range vec {
		vec[i] *= inv
	}
}

// Dot returns the inner product of a and b. Returns 0 when lengths differ or are empty.
// For L2-normalized vectors, Dot equals CosineSimilarity.
func Dot(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var sum float64
	for i := range a {
		sum += float64(a[i]) * float64(b[i])
	}
	return sum
}

// CosineSimilarity computes exact cosine similarity between two 1D float32 vectors,
// matching kg/memory/service.py::cosine_similarity (returns 0 on length mismatch or zero norm).
func CosineSimilarity(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		fa := float64(a[i])
		fb := float64(b[i])
		dot += fa * fb
		normA += fa * fa
		normB += fb * fb
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}
