// ============================================================
// retrieve.ts — Hybrid retrieval: vector kNN + full-text search → RRF fuse
//
// Do independent retrieval paths chalti hain, phir fuseHybridResults (RRF)
// dono ko ek ranked list banata hai:
//   1. Vector path  — pgvector cosine distance <=> (semantic similarity)
//   2. Keyword path — Postgres FTS: websearch_to_tsquery + ts_rank_cd
//                     (exact error codes / identifiers yahan milte hain)
//
// Scope: retrieval same *project* ke chunks tak limited hai — purani failed
// deployments ke similar errors current diagnosis ko context dete hain,
// lekin dusre users/projects ka data kabhi mix nahi hota (isolation).
// ============================================================

import { db } from '@push2prod/db';
import { fuseHybridResults } from './hybrid';
import { toVectorLiteral, type EmbeddingProvider } from './embeddings';
import type { DiagnosisEvidence } from '@push2prod/contracts';

interface ChunkRow {
  id: string;
  content: string;
  chunkIndex: number;
  startLine: number;
  endLine: number;
}

export interface RetrieveOptions {
  deploymentId: string;
  query: string;
  topK?: number;
  /** Har path se kitne candidates laayein (fusion se pehle). Default topK*4. */
  candidateK?: number;
}

/**
 * Hybrid search chalao aur fused evidence list do (generation stage ka input).
 */
export async function retrieveHybridEvidence(
  embeddingProvider: EmbeddingProvider,
  options: RetrieveOptions,
): Promise<DiagnosisEvidence[]> {
  const topK = options.topK ?? 8;
  const candidateK = options.candidateK ?? topK * 4;
  const { deploymentId, query } = options;

  if (!query.trim()) return [];

  // Scope resolve karo: deployment → project (usi project ke chunks search honge)
  const deployment = await db.deployment.findUnique({
    where: { id: deploymentId },
    select: { projectId: true },
  });
  if (!deployment) {
    throw new Error(`Deployment ${deploymentId} not found`);
  }
  const projectId = deployment.projectId;

  // Query ko embed karo (vector path ke liye)
  const [queryVector] = await embeddingProvider.embed([query]);
  const vectorLiteral = toVectorLiteral(queryVector);

  // ---- Path 1: Vector kNN (cosine) ----
  // <=> operator cosine distance deta hai; ORDER BY distance ascending = most similar pehle.
  // LIMIT candidateK rows laata hai — raw ranks fusion ke liye kaafi hote hain.
  const vectorResults = await db.$queryRaw<ChunkRow[]>`
    SELECT c."id", c."content", c."chunkIndex", c."startLine", c."endLine"
    FROM "BuildLogChunk" c
    JOIN "Deployment" d ON d."id" = c."deploymentId"
    WHERE d."projectId" = ${projectId}
      AND c."embedding" IS NOT NULL
    ORDER BY c."embedding" <=> ${vectorLiteral}::vector
    LIMIT ${candidateK}
  `;

  // ---- Path 2: Keyword / full-text (tsvector generated column) ----
  // websearch_to_tsquery natural query ("cannot find module utils") ko
  // `"cannot" & "find" & "module" & "utils"` jaisi FTS query bana deta hai.
  const keywordResults = await db.$queryRaw<ChunkRow[]>`
    SELECT c."id", c."content", c."chunkIndex", c."startLine", c."endLine"
    FROM "BuildLogChunk" c
    JOIN "Deployment" d ON d."id" = c."deploymentId"
    WHERE d."projectId" = ${projectId}
      AND c."tsv" @@ websearch_to_tsquery('english', ${query})
    ORDER BY ts_rank_cd(c."tsv", websearch_to_tsquery('english', ${query})) DESC
    LIMIT ${candidateK}
  `;

  // ---- Fusion: RRF (scores incomparable hain, ranks comparable hain) ----
  const fused = fuseHybridResults(vectorResults, keywordResults, { limit: topK });

  return fused.map(({ item, score, source }) => ({
    chunkId: item.id,
    content: item.content,
    startLine: item.startLine,
    endLine: item.endLine,
    source,
    score,
  }));
}
