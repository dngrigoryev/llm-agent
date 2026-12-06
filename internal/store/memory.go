package store

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode"
)

type memoryHit struct {
	id    int64
	text  string
	score float64
}

func (s *Store) PutMemory(ctx context.Context, text, model string, vector []float32) error {
	text = strings.TrimSpace(text)
	if text == "" || model == "" {
		return fmt.Errorf("memory requires text and an embedding model")
	}
	normalized, err := normalize(vector)
	if err != nil {
		return err
	}
	encoded := make([]byte, len(normalized)*4)
	for i, value := range normalized {
		binary.LittleEndian.PutUint32(encoded[i*4:], math.Float32bits(value))
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO memories (text,model,embedding) VALUES (?,?,?)
		ON CONFLICT(text) DO UPDATE SET model=excluded.model, embedding=excluded.embedding`, text, model, encoded)
	return err
}

func (s *Store) HasMemories(ctx context.Context) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM memories)`).Scan(&exists)
	return exists, err
}

func (s *Store) SearchMemory(ctx context.Context, text, model string, vector []float32, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	lexical, err := s.textHits(ctx, text, limit*3)
	if err != nil {
		return nil, err
	}
	var semantic []memoryHit
	if len(vector) > 0 && model != "" {
		query, err := normalize(vector)
		if err != nil {
			return nil, err
		}
		semantic, err = s.vectorHits(ctx, model, query, limit*3)
		if err != nil {
			return nil, err
		}
	}
	ranked := mergeHits(lexical, semantic)
	texts := make([]string, 0, min(limit, len(ranked)))
	for _, hit := range ranked[:min(limit, len(ranked))] {
		texts = append(texts, hit.text)
	}
	return texts, nil
}

func (s *Store) textHits(ctx context.Context, text string, limit int) ([]memoryHit, error) {
	query := ftsQuery(text)
	if query == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT rowid, text FROM memory_fts WHERE memory_fts MATCH ?
		ORDER BY rank, rowid LIMIT ?`, query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hits []memoryHit
	for rows.Next() {
		var hit memoryHit
		if err := rows.Scan(&hit.id, &hit.text); err != nil {
			return nil, err
		}
		hits = append(hits, hit)
	}
	return hits, rows.Err()
}

func (s *Store) vectorHits(ctx context.Context, model string, query []float32, limit int) ([]memoryHit, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,text,embedding FROM memories WHERE model=?`, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hits []memoryHit
	for rows.Next() {
		var hit memoryHit
		var encoded []byte
		if err := rows.Scan(&hit.id, &hit.text, &encoded); err != nil {
			return nil, err
		}
		if len(encoded) != len(query)*4 {
			continue
		}
		for i, value := range query {
			dimension := math.Float32frombits(binary.LittleEndian.Uint32(encoded[i*4:]))
			hit.score += float64(value) * float64(dimension)
		}
		if hit.score >= 0.30 {
			hits = append(hits, hit)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sortHits(hits)
	return hits[:min(limit, len(hits))], nil
}

func ftsQuery(text string) string {
	words := strings.FieldsFunc(strings.ToLower(text), func(char rune) bool {
		return !unicode.IsLetter(char) && !unicode.IsDigit(char)
	})
	terms := make([]string, 0, min(32, len(words)))
	seen := make(map[string]bool)
	for _, word := range words {
		if seen[word] {
			continue
		}
		seen[word] = true
		terms = append(terms, `"`+word+`"`)
		if len(terms) == 32 {
			break
		}
	}
	return strings.Join(terms, " OR ")
}

func normalize(vector []float32) ([]float32, error) {
	var squareSum float64
	for _, value := range vector {
		squareSum += float64(value) * float64(value)
	}
	if squareSum == 0 || math.IsInf(squareSum, 0) || math.IsNaN(squareSum) {
		return nil, fmt.Errorf("invalid embedding vector")
	}
	norm := math.Sqrt(squareSum)
	result := make([]float32, len(vector))
	for i, value := range vector {
		result[i] = float32(float64(value) / norm)
	}
	return result, nil
}

func mergeHits(rankings ...[]memoryHit) []memoryHit {
	merged := make(map[int64]memoryHit)
	for _, ranking := range rankings {
		for index, hit := range ranking {
			existing := merged[hit.id]
			hit.score = existing.score + 1/float64(61+index)
			merged[hit.id] = hit
		}
	}
	results := make([]memoryHit, 0, len(merged))
	for _, hit := range merged {
		results = append(results, hit)
	}
	sortHits(results)
	return results
}

func sortHits(hits []memoryHit) {
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score == hits[j].score {
			return hits[i].id < hits[j].id
		}
		return hits[i].score > hits[j].score
	})
}
