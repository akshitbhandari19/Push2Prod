// ============================================================
// embeddings.ts — Text → vector provider abstraction
//
// Design: retrieval (embeddings) aur generation (LLM) alag stages hain,
// isliye embedding provider ek chhota interface hai. Deployment ke hisaab
// se provider badal sakta hai bina code touch kiye:
//
//   - OPENAI_API_KEY set hai  → real semantic embeddings (text-embedding-3-small)
//     Ye pgvector mein meaningful cosine similarity deta hai.
//   - OPENAI_API_KEY nahi hai → HashEmbeddingProvider (deterministic, offline).
//     Feature-hashing (bag-of-words → hashed buckets) — ye *lexical* hai,
//     semantic nahi, lekin API key ke bina prototype/demo/eval ke liye
//     pipeline poori tarah chal jati hai. Honest label: provider name
//     "local-hash" rakha hai taaki logs mein confuse na ho.
//
// Dimension hamesha 1536 rakhi hai kyunki DB column vector(1536) hai —
// model badalna hai toh migration + re-embed dono chahiye honge.
// ============================================================

export const EMBEDDING_DIMENSIONS = 1536;

export interface EmbeddingProvider {
  /** Logs/analytics ke liye provider identifier, e.g. "openai:text-embedding-3-small". */
  readonly name: string;
  readonly dimensions: number;
  embed(texts: string[]): Promise<number[][]>;
}

// ----------------------------------------------------------------------------
// HashEmbeddingProvider — offline fallback (feature hashing)
// ----------------------------------------------------------------------------

/** FNV-1a hash — deterministic, dependency-free. */
function fnv1aHash(input: string): number {
  let hash = 0x811c9dc5;
  for (let i = 0; i < input.length; i++) {
    hash ^= input.charCodeAt(i);
    hash = Math.imul(hash, 0x01000193);
  }
  return hash >>> 0;
}

/**
 * Text ko tokens mein todo. Error codes aur identifiers (ERR_MODULE_NOT_FOUND,
 * @/lib/utils, file paths) ko intact rakho — ye wahi tokens hain jo keyword
 * search mein bhi important hain, hashing unhe buckets mein daal deta hai.
 */
function tokenize(text: string): string[] {
  return text.toLowerCase().match(/[a-z0-9@/._-]+/g) ?? [];
}

/** Tokens + bigrams ko hashed buckets mein accumulate karo (tf weighting ke saath). */
function hashToVector(text: string, dimensions: number): number[] {
  const vector = new Array<number>(dimensions).fill(0);
  const tokens = tokenize(text);

  const addFeature = (feature: string, weight: number) => {
    const bucket = fnv1aHash(feature) % dimensions;
    vector[bucket] += weight;
  };

  const counts = new Map<string, number>();
  for (const token of tokens) counts.set(token, (counts.get(token) ?? 0) + 1);
  for (const [token, count] of counts) addFeature(token, 1 + Math.log(count));

  // Bigrams: "module not" jaise phrases ko bhi distinct signal do
  for (let i = 0; i < tokens.length - 1; i++) {
    addFeature(`${tokens[i]} ${tokens[i + 1]}`, 0.5);
  }

  return l2Normalize(vector);
}

function l2Normalize(vector: number[]): number[] {
  const norm = Math.sqrt(vector.reduce((sum, v) => sum + v * v, 0));
  if (norm === 0) return vector;
  return vector.map((v) => v / norm);
}

/**
 * Cosine similarity do vectors ke beech (-1..1).
 * Hash provider vectors L2-normalized hain, lekin ye function general hai.
 */
export function cosineSimilarity(a: number[], b: number[]): number {
  if (a.length !== b.length) {
    throw new Error(`Vector dimensions mismatch: ${a.length} vs ${b.length}`);
  }
  let dot = 0;
  let normA = 0;
  let normB = 0;
  for (let i = 0; i < a.length; i++) {
    dot += a[i] * b[i];
    normA += a[i] * a[i];
    normB += b[i] * b[i];
  }
  if (normA === 0 || normB === 0) return 0;
  return dot / (Math.sqrt(normA) * Math.sqrt(normB));
}

export class HashEmbeddingProvider implements EmbeddingProvider {
  readonly name = 'local-hash';
  readonly dimensions = EMBEDDING_DIMENSIONS;

  async embed(texts: string[]): Promise<number[][]> {
    return texts.map((text) => hashToVector(text, this.dimensions));
  }
}

// ----------------------------------------------------------------------------
// OpenAIEmbeddingProvider — real semantic embeddings (no SDK, plain fetch)
// ----------------------------------------------------------------------------

export interface OpenAIEmbeddingOptions {
  apiKey: string;
  model?: string;
  dimensions?: number;
  baseUrl?: string;
}

export class OpenAIEmbeddingProvider implements EmbeddingProvider {
  readonly name: string;
  readonly dimensions: number;
  private readonly apiKey: string;
  private readonly model: string;
  private readonly baseUrl: string;

  constructor(options: OpenAIEmbeddingOptions) {
    this.apiKey = options.apiKey;
    this.model = options.model ?? 'text-embedding-3-small';
    this.dimensions = options.dimensions ?? EMBEDDING_DIMENSIONS;
    this.baseUrl = options.baseUrl ?? 'https://api.openai.com/v1';
    this.name = `openai:${this.model}`;
  }

  async embed(texts: string[]): Promise<number[][]> {
    if (texts.length === 0) return [];

    const response = await fetch(`${this.baseUrl}/embeddings`, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        Authorization: `Bearer ${this.apiKey}`,
      },
      body: JSON.stringify({
        model: this.model,
        input: texts,
        dimensions: this.dimensions,
      }),
    });

    if (!response.ok) {
      const detail = await response.text().catch(() => '');
      throw new Error(`Embedding API failed (${response.status}): ${detail.slice(0, 200)}`);
    }

    const data = (await response.json()) as {
      data: { embedding: number[]; index: number }[];
    };
    // API order guarantee nahi deta — index se sort karke original order restore karo
    return data.data
      .slice()
      .sort((x, y) => x.index - y.index)
      .map((d) => d.embedding);
  }
}

// ----------------------------------------------------------------------------
// Factory — env se provider chuno
// ----------------------------------------------------------------------------

/**
 * Env ke hisaab se embedding provider banao.
 * EMBEDDING_PROVIDER=openai|hash se force bhi kar sakte ho (default: openai jab key ho).
 */
export function createEmbeddingProviderFromEnv(
  env: NodeJS.ProcessEnv = process.env,
): EmbeddingProvider {
  const forced = env.EMBEDDING_PROVIDER?.toLowerCase();
  const apiKey = env.OPENAI_API_KEY;

  if (forced === 'hash') return new HashEmbeddingProvider();

  if (apiKey && forced !== 'local') {
    return new OpenAIEmbeddingProvider({
      apiKey,
      model: env.OPENAI_EMBEDDING_MODEL || undefined,
      dimensions: EMBEDDING_DIMENSIONS,
      baseUrl: env.OPENAI_BASE_URL || undefined,
    });
  }

  return new HashEmbeddingProvider();
}

/** pgvector literal format: "[0.1,0.2,...]" — raw SQL params mein cast karke bhejte hain. */
export function toVectorLiteral(vector: number[]): string {
  return `[${vector.join(',')}]`;
}
