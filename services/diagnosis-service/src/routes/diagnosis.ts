// ============================================================
// routes/diagnosis.ts — Diagnosis HTTP endpoints
//
// Mounted at /diagnosis (api-gateway /api/diagnosis → yahan proxy hota hai).
// Saari routes gateway se aati hain jahan session validate hokar x-user-id
// header inject hota hai — ownership check project-service pattern follow karta hai.
//
//   POST /diagnosis/deployments/:id/diagnose   → diagnosis generate karo (202-style sync response)
//   GET  /diagnosis/deployments/:id            → pehle se saved diagnosis lao
//   POST /diagnosis/deployments/:id/ingest     → sirf chunks ingest karo (eval/debug ke liye)
// ============================================================

import { Router, Request, Response } from 'express';
import { db } from '@push2prod/db';
import { logger } from '@push2prod/logger';
import { DiagnoseRequestSchema } from '@push2prod/contracts';
import type { EmbeddingProvider } from '../lib/embeddings';
import type { DiagnosisGenerator } from '../lib/generate';
import { ingestDeploymentLogs } from '../lib/store';
import { diagnoseDeployment } from '../lib/diagnose';

export interface DiagnosisServiceDeps {
  embeddingProvider: EmbeddingProvider;
  generator: DiagnosisGenerator;
}

/** Ownership check — deployment exist karti hai aur user ki project ki hai. */
async function assertDeploymentOwnership(deploymentId: string, userId: string) {
  const deployment = await db.deployment.findUnique({
    where: { id: deploymentId },
    include: { project: true },
  });
  if (!deployment || deployment.project.userId !== userId) return null;
  return deployment;
}

export function createDiagnosisRouter(deps: DiagnosisServiceDeps): Router {
  const router = Router();

  // POST /deployments/:id/diagnose — diagnosis generate karo (ya re-generate)
  router.post('/deployments/:id/diagnose', async (req: Request, res: Response) => {
    try {
      const userId = req.headers['x-user-id'] as string;
      if (!userId) {
        res.status(401).json({ status: 'error', message: 'Unauthorized' });
        return;
      }

      const { id: deploymentId } = req.params;
      const deployment = await assertDeploymentOwnership(deploymentId, userId);
      if (!deployment) {
        res.status(404).json({ status: 'error', message: 'Deployment not found or unauthorized' });
        return;
      }

      // Body optional hai — empty body pe default topK use hoga
      const parsed = DiagnoseRequestSchema.safeParse(req.body ?? {});
      if (!parsed.success) {
        res.status(400).json({
          status: 'error',
          message: 'Invalid diagnose request',
          errors: parsed.error.flatten().fieldErrors,
        });
        return;
      }

      const diagnosis = await diagnoseDeployment(
        deps.embeddingProvider,
        deps.generator,
        deploymentId,
        { topK: parsed.data.topK },
      );

      res.json({ status: 'success', diagnosis });
    } catch (error: any) {
      logger.error('Failed to diagnose deployment:', error);
      const isNotFound = typeof error?.message === 'string' && error.message.includes('not found');
      res.status(isNotFound ? 404 : 422).json({
        status: 'error',
        message: error?.message || 'Failed to generate diagnosis',
      });
    }
  });

  // GET /deployments/:id — saved diagnosis lao (generate nahi karta)
  router.get('/deployments/:id', async (req: Request, res: Response) => {
    try {
      const userId = req.headers['x-user-id'] as string;
      if (!userId) {
        res.status(401).json({ status: 'error', message: 'Unauthorized' });
        return;
      }

      const { id: deploymentId } = req.params;
      const deployment = await assertDeploymentOwnership(deploymentId, userId);
      if (!deployment) {
        res.status(404).json({ status: 'error', message: 'Deployment not found or unauthorized' });
        return;
      }

      const diagnosis = await db.deploymentDiagnosis.findUnique({
        where: { deploymentId },
      });

      if (!diagnosis) {
        res.status(404).json({
          status: 'error',
          message: 'No diagnosis generated yet for this deployment',
        });
        return;
      }

      res.json({
        status: 'success',
        diagnosis: {
          ...diagnosis,
          createdAt: diagnosis.createdAt.toISOString(),
          updatedAt: diagnosis.updatedAt.toISOString(),
        },
      });
    } catch (error) {
      logger.error('Failed to fetch diagnosis:', error);
      res.status(500).json({ status: 'error', message: 'Failed to fetch diagnosis' });
    }
  });

  // POST /deployments/:id/ingest — sirf ingestion (debug/eval endpoint)
  router.post('/deployments/:id/ingest', async (req: Request, res: Response) => {
    try {
      const userId = req.headers['x-user-id'] as string;
      if (!userId) {
        res.status(401).json({ status: 'error', message: 'Unauthorized' });
        return;
      }

      const { id: deploymentId } = req.params;
      const deployment = await assertDeploymentOwnership(deploymentId, userId);
      if (!deployment) {
        res.status(404).json({ status: 'error', message: 'Deployment not found or unauthorized' });
        return;
      }

      const result = await ingestDeploymentLogs(deps.embeddingProvider, deploymentId);
      res.json({ status: 'success', ingestion: result });
    } catch (error) {
      logger.error('Failed to ingest deployment logs:', error);
      res.status(500).json({ status: 'error', message: 'Failed to ingest deployment logs' });
    }
  });

  return router;
}
