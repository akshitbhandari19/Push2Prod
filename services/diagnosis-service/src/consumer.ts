// ============================================================
// consumer.ts — Redis Stream consumer (auto-diagnosis trigger)
//
// Build failed hote hi build-controller "diagnosis-jobs" stream mein
// XADD karta hai. Ye consumer use pick karke diagnoseDeployment chalata hai.
// Pattern build-controller ke worker loop jaisi hai:
//   - Consumer group + XAUTOCLAIM crash recovery (pending jobs reclaim hote hain)
//   - XACK sirf success par — failure par pending rehti hai, baad mein retry
//
// HTTP API se independent hai: Redis down ho toh consumer fail hoga lekin
// manual POST /diagnose endpoint phir bhi kaam karega (index.ts mein catch hai).
// ============================================================

import crypto from 'crypto';
import { createClient, RedisClientType } from 'redis';
import { config } from '@push2prod/config';
import { logger } from '@push2prod/logger';
import { DiagnosisJobPayloadSchema } from '@push2prod/contracts';
import type { EmbeddingProvider } from './lib/embeddings';
import type { DiagnosisGenerator } from './lib/generate';
import { diagnoseDeployment } from './lib/diagnose';

export const DIAGNOSIS_STREAM = 'diagnosis-jobs';
export const DIAGNOSIS_GROUP = 'diagnosis-service-group';

export interface DiagnosisConsumerDeps {
  embeddingProvider: EmbeddingProvider;
  generator: DiagnosisGenerator;
}

/** Ek job process karo — success par XACK, failure par pending (retry XAUTOCLAIM se). */
async function processDiagnosisJob(
  redisClient: RedisClientType,
  messageId: string,
  payload: Record<string, string>,
  deps: DiagnosisConsumerDeps,
): Promise<void> {
  const parsed = DiagnosisJobPayloadSchema.safeParse(payload);
  if (!parsed.success) {
    logger.error(`Invalid diagnosis job payload ${messageId}:`, payload);
    // Poison message — retry se theek nahi hoga, ACK karke hata do
    await redisClient.xAck(DIAGNOSIS_STREAM, DIAGNOSIS_GROUP, messageId);
    return;
  }

  const { deploymentId } = parsed.data;
  try {
    await diagnoseDeployment(deps.embeddingProvider, deps.generator, deploymentId);
    await redisClient.xAck(DIAGNOSIS_STREAM, DIAGNOSIS_GROUP, messageId);
    logger.info(`Diagnosis job ${messageId} for ${deploymentId} completed`);
  } catch (error) {
    // XACK nahi karte — message pending rahega, XAUTOCLAIM ise baad mein retry karega
    logger.error(`Diagnosis job ${messageId} for ${deploymentId} failed (will retry):`, error);
  }
}

/**
 * Consumer loop start karo. Ye promise kabhi resolve nahi hota (infinite loop)
 * jab tak Redis connection fatal error na de — caller .catch lagaye.
 */
export async function startDiagnosisConsumer(deps: DiagnosisConsumerDeps): Promise<void> {
  const workerId = `diagnosis-worker-${crypto.randomBytes(4).toString('hex')}`;
  const redisClient = createClient({ url: config.redisUrl }) as RedisClientType;

  redisClient.on('error', (err) => logger.error(`[${workerId}] Redis error:`, err));

  await redisClient.connect();
  logger.info(`[${workerId}] Connected to Redis`);

  try {
    await redisClient.xGroupCreate(DIAGNOSIS_STREAM, DIAGNOSIS_GROUP, '0', { MKSTREAM: true });
    logger.info(`[${workerId}] Created consumer group ${DIAGNOSIS_GROUP}`);
  } catch (err: any) {
    if (err.message?.includes('BUSYGROUP')) {
      logger.info(`[${workerId}] Consumer group already exists`);
    } else {
      throw err;
    }
  }

  logger.info(`[${workerId}] Listening for diagnosis jobs on "${DIAGNOSIS_STREAM}"...`);

  while (true) {
    try {
      const response = await redisClient.xReadGroup(
        DIAGNOSIS_GROUP,
        workerId,
        [{ key: DIAGNOSIS_STREAM, id: '>' }],
        { COUNT: 1, BLOCK: 5000 },
      );

      if (response && response.length > 0) {
        for (const message of response[0].messages) {
          await processDiagnosisJob(
            redisClient,
            message.id,
            message.message as Record<string, string>,
            deps,
          );
        }
      }

      // Crash recovery: 60s+ purane pending jobs claim karo
      const claimRes = await redisClient.xAutoClaim(
        DIAGNOSIS_STREAM,
        DIAGNOSIS_GROUP,
        workerId,
        60000,
        '0-0',
        { COUNT: 1 },
      );

      if (claimRes?.messages?.length) {
        for (const message of claimRes.messages) {
          if (!message) continue;
          logger.warn(`[${workerId}] Auto-claimed pending diagnosis job: ${message.id}`);
          await processDiagnosisJob(
            redisClient,
            message.id,
            message.message as Record<string, string>,
            deps,
          );
        }
      }
    } catch (error) {
      logger.error(`[${workerId}] Error in diagnosis consumer loop:`, error);
      await new Promise((resolve) => setTimeout(resolve, 2000));
    }
  }
}
