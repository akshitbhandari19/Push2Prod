// ============================================================
// Diagnosis Service — Express API (semantic build-failure diagnosis)
//
// Ye service do stages mein kaam karti hai:
//   Retrieval:  build logs ke chunks pgvector mein (semantic + keyword hybrid)
//   Generation: retrieved evidence se LLM/heuristic diagnosis
//
// Routes (gateway se /api/diagnosis/* yahan aata hai):
//   POST /diagnosis/deployments/:id/diagnose
//   GET  /diagnosis/deployments/:id
//   POST /diagnosis/deployments/:id/ingest
//   GET  /health
//
// Auto-trigger: failed build par build-controller "diagnosis-jobs" stream
// mein XADD karta hai; consumer.ts us stream ko consume karke diagnosis
// auto-generate karta hai. Manual endpoint bhi available hai.
// ============================================================

import { config } from '@push2prod/config';
import { logger } from '@push2prod/logger';
import { db } from '@push2prod/db';
import { startDiagnosisConsumer } from './consumer';

import express from 'express';
import cors from 'cors';

import { createDiagnosisRouter } from './routes/diagnosis';
import { createEmbeddingProviderFromEnv } from './lib/embeddings';
import { createDiagnosisGeneratorFromEnv } from './lib/generate';

const app = express();
app.use(cors());
app.use(express.json());

// Providers env se bante hain (OPENAI_API_KEY hai toh real semantic + LLM,
// warna offline hash embeddings + heuristic generator — prototype mode)
const embeddingProvider = createEmbeddingProviderFromEnv();
const generator = createDiagnosisGeneratorFromEnv();

logger.info(`Diagnosis embeddings provider: ${embeddingProvider.name}`);
logger.info(`Diagnosis generator provider: ${generator.name}`);

app.use('/diagnosis', createDiagnosisRouter({ embeddingProvider, generator }));

// Health check — DB + pgvector extension dono verify karo
app.get('/health', async (req, res) => {
  let dbStatus = 'disconnected';
  let pgvectorStatus = 'missing';

  try {
    await db.$queryRaw`SELECT 1`;
    dbStatus = 'connected';

    const rows = await db.$queryRaw<{ installed: boolean }[]>`
      SELECT EXISTS (
        SELECT 1 FROM pg_extension WHERE extname = 'vector'
      ) AS installed
    `;
    pgvectorStatus = rows[0]?.installed ? 'installed' : 'missing';
  } catch (error) {
    logger.error('Database health check failed:', error);
  }

  const isHealthy = dbStatus === 'connected' && pgvectorStatus === 'installed';

  res.status(isHealthy ? 200 : 500).json({
    service: 'diagnosis-service',
    status: isHealthy ? 'healthy' : 'unhealthy',
    dependencies: {
      postgres: dbStatus,
      pgvector: pgvectorStatus,
    },
    providers: {
      embeddings: embeddingProvider.name,
      generator: generator.name,
    },
    timestamp: new Date().toISOString(),
  });
});

const startServer = () => {
  // Auto-diagnosis consumer (background) — Redis down ho toh bhi HTTP API chalti rahegi,
  // manual diagnosis endpoint consumer ke bina bhi available hai.
  startDiagnosisConsumer({ embeddingProvider, generator })
    .catch((err) => logger.error('Diagnosis consumer failed to start (HTTP API still up):', err));

  app.listen(config.diagnosisServicePort, () => {
    logger.info(`Diagnosis service started on port ${config.diagnosisServicePort}`);
  });
};

startServer();
