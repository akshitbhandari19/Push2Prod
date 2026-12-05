// ============================================================
// diagnose.ts — Diagnosis orchestration (retrieval → generation)
//
// Ek deployment ke liye poora flow:
//   1. Agar chunks DB mein nahi hain → ingest karo (chunk + embed + store)
//   2. Logs se error-summary query banao
//   3. Hybrid retrieval (vector + keyword, RRF fused) → evidence
//   4. Generator se structured diagnosis banao
//   5. DeploymentDiagnosis table mein upsert karo (re-run = update)
//
// Retrieval aur generation alag stages hain — is file ka kaam sirf dono ko
// sahi order mein jodna aur result persist karna hai.
// ============================================================

import { db } from '@push2prod/db';
import { logger } from '@push2prod/logger';
import type { DeploymentDiagnosisResponse, DiagnosisEvidence } from '@push2prod/contracts';
import { buildDiagnosisQuery } from './chunk';
import type { EmbeddingProvider } from './embeddings';
import { ingestDeploymentLogs, hasChunks } from './store';
import { retrieveHybridEvidence } from './retrieve';
import type { DiagnosisGenerator } from './generate';

export interface DiagnoseOptions {
  topK?: number;
}

/**
 * Ek deployment ki diagnosis generate karke store karo aur response do.
 * Auto-trigger (Redis consumer) aur manual POST /diagnose dono isi function ko call karte hain.
 */
export async function diagnoseDeployment(
  embeddingProvider: EmbeddingProvider,
  generator: DiagnosisGenerator,
  deploymentId: string,
  options: DiagnoseOptions = {},
): Promise<DeploymentDiagnosisResponse> {
  const topK = options.topK ?? 8;

  const deployment = await db.deployment.findUnique({
    where: { id: deploymentId },
    select: { id: true },
  });
  if (!deployment) {
    throw new Error(`Deployment ${deploymentId} not found`);
  }

  // Stage 0: Ingestion (sirf pehli baar — chunks already hain toh skip)
  if (!(await hasChunks(deploymentId))) {
    const result = await ingestDeploymentLogs(embeddingProvider, deploymentId);
    if (result.chunkCount === 0) {
      throw new Error(`Deployment ${deploymentId} ke liye koi build logs nahi mile — diagnosis impossible hai`);
    }
  }

  // Stage 1: Query banao (error lines summary)
  const logs = await db.buildLog.findMany({
    where: { deploymentId },
    orderBy: { createdAt: 'asc' },
    select: { message: true },
  });
  const query = buildDiagnosisQuery(logs);

  // Stage 2: Retrieval (hybrid: vector + keyword → RRF)
  const evidence = await retrieveHybridEvidence(embeddingProvider, {
    deploymentId,
    query,
    topK,
  });

  if (evidence.length === 0) {
    throw new Error(`Deployment ${deploymentId} ke liye koi relevant log chunks retrieve nahi hue`);
  }

  // Stage 3: Generation (LLM ya heuristic fallback)
  const generated = await generator.generate(query, evidence);

  // Stage 4: Persist (upsert — ek deployment = ek diagnosis, re-run update karta hai)
  const saved = await db.deploymentDiagnosis.upsert({
    where: { deploymentId },
    create: {
      deploymentId,
      rootCause: generated.rootCause,
      suggestedFix: generated.suggestedFix,
      confidence: generated.confidence,
      provider: generator.name,
      evidence: evidence as unknown as object,
    },
    update: {
      rootCause: generated.rootCause,
      suggestedFix: generated.suggestedFix,
      confidence: generated.confidence,
      provider: generator.name,
      evidence: evidence as unknown as object,
    },
  });

  logger.info(
    `Diagnosis generated for ${deploymentId} via ${generator.name} (confidence ${generated.confidence.toFixed(2)}, ${evidence.length} evidence chunks)`,
  );

  return toDiagnosisResponse(saved);
}

function toDiagnosisResponse(row: {
  id: string;
  deploymentId: string;
  rootCause: string;
  suggestedFix: string;
  confidence: number;
  provider: string;
  evidence: unknown;
  createdAt: Date;
  updatedAt: Date;
}): DeploymentDiagnosisResponse {
  return {
    id: row.id,
    deploymentId: row.deploymentId,
    rootCause: row.rootCause,
    suggestedFix: row.suggestedFix,
    confidence: row.confidence,
    provider: row.provider,
    evidence: (row.evidence as DiagnosisEvidence[]) ?? [],
    createdAt: row.createdAt.toISOString(),
    updatedAt: row.updatedAt.toISOString(),
  };
}
