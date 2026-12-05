// ============================================================
// store.ts — Log chunks ko embed karke pgvector mein store karna (ingestion)
//
// Pipeline: BuildLog rows → chunkBuildLogs → EmbeddingProvider.embed →
// raw SQL INSERT (Prisma vector column ko natively model nahi karta,
// isliye $executeRaw se literal cast karke insert karte hain).
//
// Idempotency: re-ingest par purane chunks delete karke naye daalte hain
// (ek transaction mein) — logs append-only hote hain, lekin re-run safe hona chahiye.
// ============================================================

import crypto from 'crypto';
import { db } from '@push2prod/db';
import { logger } from '@push2prod/logger';
import { chunkBuildLogs, type LogChunk } from './chunk';
import { toVectorLiteral, type EmbeddingProvider } from './embeddings';

export interface IngestResult {
  deploymentId: string;
  chunkCount: number;
  provider: string;
}

/**
 * Ek deployment ke saare BuildLog lines chunk karke embed karo aur DB mein store karo.
 * Returns chunkCount (0 agar logs khaali hain).
 */
export async function ingestDeploymentLogs(
  embeddingProvider: EmbeddingProvider,
  deploymentId: string,
): Promise<IngestResult> {
  const logs = await db.buildLog.findMany({
    where: { deploymentId },
    orderBy: { createdAt: 'asc' },
    select: { message: true },
  });

  const chunks: LogChunk[] = chunkBuildLogs(logs);

  if (chunks.length === 0) {
    logger.warn(`No log lines to ingest for deployment ${deploymentId}`);
    return { deploymentId, chunkCount: 0, provider: embeddingProvider.name };
  }

  const vectors = await embeddingProvider.embed(chunks.map((c) => c.content));
  if (vectors.length !== chunks.length) {
    throw new Error(
      `Embedding count mismatch: expected ${chunks.length}, got ${vectors.length}`,
    );
  }
  vectors.forEach((vector, i) => {
    if (vector.length !== embeddingProvider.dimensions) {
      throw new Error(
        `Embedding dimension mismatch (chunk ${i}): expected ${embeddingProvider.dimensions}, got ${vector.length}. ` +
          'DB column is vector(1536) — provider/model change par re-embed + migration chahiye.',
      );
    }
  });

  // Transaction: purane chunks delete + naye insert — half-state kabhi nahi dikhega
  const operations = [
    db.$executeRaw`DELETE FROM "BuildLogChunk" WHERE "deploymentId" = ${deploymentId}`,
    ...chunks.map((chunk, i) => {
      const id = crypto.randomUUID();
      const vectorLiteral = toVectorLiteral(vectors[i]);
      return db.$executeRaw`
        INSERT INTO "BuildLogChunk" ("id", "content", "chunkIndex", "startLine", "endLine", "embedding", "deploymentId")
        VALUES (${id}, ${chunk.content}, ${chunk.chunkIndex}, ${chunk.startLine}, ${chunk.endLine},
                ${vectorLiteral}::vector, ${deploymentId})
      `;
    }),
  ];
  await db.$transaction(operations);

  logger.info(
    `Ingested ${chunks.length} chunks for deployment ${deploymentId} via ${embeddingProvider.name}`,
  );
  return { deploymentId, chunkCount: chunks.length, provider: embeddingProvider.name };
}

/** Kya is deployment ke chunks pehle se DB mein hain? (diagnose flow isse decide karega) */
export async function hasChunks(deploymentId: string): Promise<boolean> {
  const count = await db.buildLogChunk.count({ where: { deploymentId } });
  return count > 0;
}
