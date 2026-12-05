// Unit tests for diagnosis-service pure core (chunking, embeddings, hybrid fusion).
// Run: pnpm --filter @push2prod/diagnosis-service test   (tsc build + node --test)
// Tests dist/ ke compiled CommonJS output ko import karte hain — koi test framework dependency nahi.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createRequire } from 'node:module';

const require = createRequire(import.meta.url);
const { chunkBuildLogs, buildDiagnosisQuery, cleanLogLine } = require('../dist/lib/chunk.js');
const { HashEmbeddingProvider, cosineSimilarity, EMBEDDING_DIMENSIONS } =
  require('../dist/lib/embeddings.js');
const { fuseHybridResults } = require('../dist/lib/hybrid.js');
const { HeuristicDiagnosisGenerator } = require('../dist/lib/generate.js');

test('cleanLogLine strips ANSI escape codes', () => {
  assert.equal(cleanLogLine('\u001b[31mError\u001b[0m failed  '), 'Error failed');
});

test('chunkBuildLogs groups lines, preserves original line numbers, and bounds size', () => {
  const lines = Array.from({ length: 100 }, (_, i) => ({
    message: `line ${i} ${'x'.repeat(40)}`,
  }));
  const chunks = chunkBuildLogs(lines, { maxChars: 500, overlapLines: 2 });

  assert.ok(chunks.length > 1, 'expected multiple chunks');
  for (const chunk of chunks) {
    assert.ok(chunk.content.length <= 500 + 200, `chunk too large: ${chunk.content.length}`);
    assert.ok(chunk.endLine >= chunk.startLine);
  }
  // chunkIndex ordered 0..n
  chunks.forEach((c, i) => assert.equal(c.chunkIndex, i));
  // first chunk starts at first non-empty line
  assert.equal(chunks[0].startLine, 0);
});

test('chunkBuildLogs skips empty lines but keeps original indexes', () => {
  const chunks = chunkBuildLogs([
    { message: '' },
    { message: 'Cannot find module "@/lib/utils"' },
    { message: '   ' },
  ]);
  assert.equal(chunks.length, 1);
  assert.equal(chunks[0].startLine, 1);
  assert.equal(chunks[0].endLine, 1);
});

test('chunkBuildLogs returns [] for empty input', () => {
  assert.deepEqual(chunkBuildLogs([]), []);
  assert.deepEqual(chunkBuildLogs([{ message: '  ' }]), []);
});

test('buildDiagnosisQuery prefers error lines over generic tail lines', () => {
  const query = buildDiagnosisQuery([
    { message: 'installing dependencies...' },
    { message: 'Error: Cannot find module "@/lib/utils"' },
    { message: 'ELIFECYCLE Command failed with exit code 1' },
  ]);
  assert.match(query, /Cannot find module/);
  assert.match(query, /exit code 1/);
  assert.doesNotMatch(query, /installing dependencies/);
});

test('HashEmbeddingProvider is deterministic, normalized, and correct dimension', async () => {
  const provider = new HashEmbeddingProvider();
  const [a, b, c] = await provider.embed([
    'Cannot find module "@/lib/utils"',
    'Cannot find module "@/lib/utils"',
    'build succeeded with no warnings',
  ]);
  assert.equal(a.length, EMBEDDING_DIMENSIONS);
  assert.equal(await cosineSimilarity(a, b), 1); // identical text → identical vector
  assert.ok(cosineSimilarity(a, c) < 1, 'unrelated text should not be identical');
  const norm = Math.sqrt(a.reduce((s, v) => s + v * v, 0));
  assert.ok(Math.abs(norm - 1) < 1e-9, `expected unit norm, got ${norm}`);
});

test('fuseHybridResults merges vector + keyword lists with RRF and dedupes by id', () => {
  const v1 = { id: 'c1' };
  const v2 = { id: 'c2' };
  const v3 = { id: 'c3' };
  const k1 = { id: 'c2' }; // same chunk found by both paths → "hybrid"
  const k2 = { id: 'c4' }; // keyword-only (exact identifier match)

  const fused = fuseHybridResults([v1, v2, v3], [k1, k2], { limit: 10 });

  // c2 appears in both lists → highest fused score
  assert.equal(fused[0].item.id, 'c2');
  assert.equal(fused[0].source, 'hybrid');
  // all 4 unique chunks present exactly once
  assert.deepEqual(
    fused.map((f) => f.item.id).sort(),
    ['c1', 'c2', 'c3', 'c4'],
  );
  // keyword-only item is labelled correctly
  assert.equal(fused.find((f) => f.item.id === 'c4').source, 'keyword');
  // scores are descending
  for (let i = 0; i < fused.length - 1; i++) {
    assert.ok(fused[i].score >= fused[i + 1].score);
  }
});

test('fuseHybridResults respects limit and handles empty inputs', () => {
  assert.deepEqual(fuseHybridResults([], []), []);
  const fused = fuseHybridResults([{ id: 'a' }, { id: 'b' }], [], { limit: 1 });
  assert.equal(fused.length, 1);
});

test('HeuristicDiagnosisGenerator detects OOM (exit 137) failures', async () => {
  const generator = new HeuristicDiagnosisGenerator();
  const diagnosis = await generator.generate('Killed exit code 137', [
    {
      chunkId: 'c1',
      content: 'FATAL ERROR: Reached heap limit Allocation failed - JavaScript heap out of memory',
      startLine: 10,
      endLine: 12,
      source: 'hybrid',
      score: 0.1,
    },
  ]);
  assert.match(diagnosis.rootCause, /OOM|memory/i);
  assert.match(diagnosis.suggestedFix, /MEMORY_LIMIT/);
  assert.ok(diagnosis.confidence >= 0.8);
});

test('HeuristicDiagnosisGenerator extracts missing module name', async () => {
  const generator = new HeuristicDiagnosisGenerator();
  const diagnosis = await generator.generate("Cannot find module '@/lib/utils'", [
    {
      chunkId: 'c2',
      content: "Error: Cannot find module '@/lib/utils'\nRequire stack: src/app/page.tsx",
      startLine: 40,
      endLine: 42,
      source: 'keyword',
      score: 0.05,
    },
  ]);
  assert.match(diagnosis.rootCause, /@\/lib\/utils/);
  assert.ok(diagnosis.confidence >= 0.85);
});

test('HeuristicDiagnosisGenerator falls back safely on unknown patterns', async () => {
  const generator = new HeuristicDiagnosisGenerator();
  const diagnosis = await generator.generate('something weird happened', [
    {
      chunkId: 'c3',
      content: 'weird failure nobody has seen before',
      startLine: 0,
      endLine: 0,
      source: 'vector',
      score: 0.01,
    },
  ]);
  assert.ok(diagnosis.confidence <= 0.5, 'unknown pattern → low confidence');
  assert.match(diagnosis.suggestedFix, /\?|lines/i);
});
