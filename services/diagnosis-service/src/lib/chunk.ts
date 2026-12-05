// ============================================================
// chunk.ts — Build logs ko embedding-ready chunks mein todna
//
// BuildLog table mein har row ek raw log line hai (stdout/stderr merged).
// Lines ko 1-by-1 embed karna galat hai: ek line mein context nahi hota
// ("at ModuleJob.run" akela meaningless hai). Isliye hum consecutive lines
// ko grouped chunks mein band karte hain — error blocks ek saath rehte hain,
// stack traces nahi toot-te, aur chunk size bounded rehti hai (token cost control).
//
// Ye module pure hai (koi DB/network nahi) — isliye unit-testable hai.
// ============================================================

/** Ek raw BuildLog row ka minimal shape (Prisma row se compatible). */
export interface BuildLogLine {
  message: string;
}

/** Ek chunk jo DB mein store hoga (content + original line range). */
export interface LogChunk {
  content: string;
  /** Chunk ka order deployment ke andar (0-based). */
  chunkIndex: number;
  /** Original BuildLog lines mein (0-based) starting line. */
  startLine: number;
  /** Original BuildLog lines mein ending line (inclusive). */
  endLine: number;
}

export interface ChunkOptions {
  /** Chunk ki max characters (~4 chars ≈ 1 token, toh 1400 ≈ 350 tokens). */
  maxChars?: number;
  /** Agle chunk mein kitni pichli lines repeat hongi (boundary pe context loss rokne ke liye). */
  overlapLines?: number;
}

const DEFAULT_MAX_CHARS = 1400;
const DEFAULT_OVERLAP_LINES = 2;
// ANSI escape codes (colors) embeddings ko pollute karte hain — pehle strip karo.
const ANSI_ESCAPE_REGEX = /\u001b\[[0-9;]*m/g;

/** Ek log line ko clean karo: ANSI codes hatao, trailing whitespace trim karo. */
export function cleanLogLine(raw: string): string {
  return raw.replace(ANSI_ESCAPE_REGEX, '').trimEnd();
}

/** Ek bahut lambi line ko maxChars-sized pieces mein todo (minified output protection). */
function splitLongLine(line: string, maxChars: number): string[] {
  if (line.length <= maxChars) return [line];
  const pieces: string[] = [];
  for (let i = 0; i < line.length; i += maxChars) {
    pieces.push(line.slice(i, i + maxChars));
  }
  return pieces;
}

/**
 * Raw log lines se chunks banao.
 *
 * Algorithm: lines ko order mein accumulate karo jab tak maxChars na bhar jaye,
 * phir chunk emit karke agle chunk mein last `overlapLines` lines repeat karo
 * (taaki chunk boundary pe aaya error context dono chunks mein dikhe).
 * Empty lines skip hote hain lekin line numbers original indexes hi rehte hain —
 * UI mein evidence original log position pe point karega.
 */
export function chunkBuildLogs(lines: BuildLogLine[], options: ChunkOptions = {}): LogChunk[] {
  const maxChars = options.maxChars ?? DEFAULT_MAX_CHARS;
  const overlapLines = options.overlapLines ?? DEFAULT_OVERLAP_LINES;

  // Step 1: lines clean karo + lambi lines todo, original index preserve karke
  interface NormalizedLine { text: string; lineIndex: number }
  const normalized: NormalizedLine[] = [];
  lines.forEach((line, idx) => {
    const cleaned = cleanLogLine(line.message);
    if (!cleaned.trim()) return; // empty lines chunks mein noise hain
    for (const piece of splitLongLine(cleaned, maxChars)) {
      normalized.push({ text: piece, lineIndex: idx });
    }
  });

  if (normalized.length === 0) return [];

  // Step 2: maxChars bound pe greedy grouping + overlap
  const chunks: LogChunk[] = [];
  let current: NormalizedLine[] = [];
  let currentChars = 0;

  const flush = () => {
    if (current.length === 0) return;
    chunks.push({
      content: current.map((l) => l.text).join('\n'),
      chunkIndex: chunks.length,
      startLine: current[0].lineIndex,
      endLine: current[current.length - 1].lineIndex,
    });
  };

  for (const line of normalized) {
    // Chunk bhar gaya hai toh emit karo, aur overlap lines agle chunk mein seedh rakho
    if (current.length > 0 && currentChars + line.text.length > maxChars) {
      const overlap = overlapLines > 0 ? current.slice(-overlapLines) : [];
      flush();
      current = [...overlap];
      currentChars = current.reduce((sum, l) => sum + l.text.length + 1, 0);
    }
    current.push(line);
    currentChars += line.text.length + 1;
  }
  flush();

  return chunks;
}

// ============================================================================
// Error summary extraction — generation stage ke liye "query" banana
// Vector search ko ek meaningful query chahiye. Poore logs query nahi hote;
// sirf error-containing lines (last wali sabse relevant) query banti hain.
// ============================================================================

const ERROR_LINE_REGEX =
  /(error|failed|exception|Cannot find|Module not found|ERR_[A-Z_]+|OOM|out of memory|killed|exit code|SyntaxError|TypeError|ReferenceError|ENOENT|EACCES)/i;

/** Log lines mein se error wali lines nikalo (order preserve, last `maxLines` tak). */
export function extractErrorLines(lines: BuildLogLine[], maxLines = 20): string[] {
  const errorLines = lines
    .map((l) => cleanLogLine(l.message))
    .filter((msg) => msg.trim() && ERROR_LINE_REGEX.test(msg));
  return errorLines.slice(-maxLines);
}

/**
 * Diagnosis ke liye query text banao: error lines ka joined summary.
 * Agar koi error line nahi mili toh last 20 lines use karo (best-effort fallback).
 */
export function buildDiagnosisQuery(lines: BuildLogLine[]): string {
  const errorLines = extractErrorLines(lines);
  if (errorLines.length > 0) return errorLines.join('\n');
  return lines
    .map((l) => cleanLogLine(l.message))
    .filter((msg) => msg.trim())
    .slice(-20)
    .join('\n');
}
