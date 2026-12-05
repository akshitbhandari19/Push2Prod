'use client';

// ============================================================
// DiagnosisPanel — Semantic build-failure diagnosis UI
//
// Ek failed deployment ke liye:
//   1. Pehle saved diagnosis fetch karta hai (auto-generated ho sakti hai)
//   2. Nahi hai toh "Generate diagnosis" button dikhata hai
//   3. Diagnosis ke saath-sath evidence chunks (retrieved log lines) dikhata
//      hai — taaki user khud verify kar sake ki diagnosis grounded hai
//
// Is component ko Next 16 client-component pattern follow karke banaya gaya
// hai ('use client' + hooks, existing LogsPanel jaisa hi style).
// ============================================================

import { useEffect, useState } from 'react';
import { fetchApi } from '@/lib/api';

// Contracts (@push2prod/contracts) ke DeploymentDiagnosisResponse jaisa shape —
// web app us package ko depend nahi karta, isliye local mirror type rakha hai.
interface DiagnosisEvidence {
  chunkId: string;
  content: string;
  startLine: number;
  endLine: number;
  source: 'vector' | 'keyword' | 'hybrid';
  score: number;
}

interface Diagnosis {
  id: string;
  deploymentId: string;
  rootCause: string;
  suggestedFix: string;
  confidence: number;
  provider: string;
  evidence: DiagnosisEvidence[];
  createdAt: string;
  updatedAt: string;
}

const SOURCE_STYLES: Record<DiagnosisEvidence['source'], string> = {
  vector: 'bg-accent/10 text-accent',
  keyword: 'bg-warning/10 text-warning',
  hybrid: 'bg-success/10 text-success',
};

export default function DiagnosisPanel({
  deploymentId,
  userId,
}: {
  deploymentId: string;
  userId: string;
}) {
  const [diagnosis, setDiagnosis] = useState<Diagnosis | null>(null);
  const [loading, setLoading] = useState(true);
  const [generating, setGenerating] = useState(false);
  const [error, setError] = useState<string | null>(null);

  // Mount par saved diagnosis lao (auto-generated bhi yahi milegi)
  useEffect(() => {
    let cancelled = false;
    (async () => {
      try {
        const res = await fetchApi(`/diagnosis/deployments/${deploymentId}`, {
          headers: { 'x-user-id': userId },
        });
        const data = await res.json().catch(() => null);
        if (cancelled) return;
        if (res.ok && data?.status === 'success') {
          setDiagnosis(data.diagnosis);
        }
        // 404 = abhi diagnosis nahi bani — ye normal hai, button dikhega
      } catch {
        if (!cancelled) setError('Diagnosis service unreachable. Please try again in a moment.');
      } finally {
        if (!cancelled) setLoading(false);
      }
    })();
    return () => { cancelled = true; };
  }, [deploymentId, userId]);

  const handleGenerate = async () => {
    setGenerating(true);
    setError(null);
    try {
      const res = await fetchApi(`/diagnosis/deployments/${deploymentId}/diagnose`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'x-user-id': userId },
        body: JSON.stringify({ topK: 8 }),
      });
      const data = await res.json().catch(() => null);
      if (res.ok && data?.status === 'success') {
        setDiagnosis(data.diagnosis);
      } else {
        setError(data?.message || 'Could not generate a diagnosis. Please check the build logs.');
      }
    } catch {
      setError('Diagnosis service unreachable. Please try again in a moment.');
    } finally {
      setGenerating(false);
    }
  };

  if (loading) {
    return (
      <div className="px-6 py-4 text-sm text-text-mute animate-pulse">
        Loading diagnosis…
      </div>
    );
  }

  return (
    <div className="px-6 py-5 space-y-4">
      <div className="flex items-center justify-between gap-3 flex-wrap">
        <h3 className="text-sm font-semibold text-text-ink">🤖 Build Diagnosis</h3>
        {!diagnosis && (
          <button
            onClick={handleGenerate}
            disabled={generating}
            className="text-xs font-medium text-accent-foreground bg-accent px-3 py-1.5 rounded-md hover:bg-accent-hover disabled:opacity-50"
          >
            {generating ? 'Diagnosing…' : 'Generate diagnosis'}
          </button>
        )}
        {diagnosis && (
          <button
            onClick={handleGenerate}
            disabled={generating}
            className="text-xs font-medium text-accent bg-accent/10 border border-accent/20 px-3 py-1.5 rounded-md hover:bg-accent/20 disabled:opacity-50"
          >
            {generating ? 'Re-diagnosing…' : '↻ Re-diagnose'}
          </button>
        )}
      </div>

      {error && (
        <p className="text-xs text-error bg-error/10 border border-error/20 px-3 py-2 rounded">{error}</p>
      )}

      {!diagnosis && !error && (
        <p className="text-sm text-text-mute">
          No diagnosis has been generated for this deployment yet. Diagnoses are
          auto-generated for failed builds — or generate one manually.
        </p>
      )}

      {diagnosis && (
        <>
          <div>
            <p className="text-[11px] font-semibold uppercase tracking-wider text-text-mute">Root cause</p>
            <p className="text-sm text-text-ink mt-1 whitespace-pre-wrap">{diagnosis.rootCause}</p>
          </div>

          <div>
            <p className="text-[11px] font-semibold uppercase tracking-wider text-text-mute">Suggested fix</p>
            <p className="text-sm text-text-ink mt-1 whitespace-pre-wrap">{diagnosis.suggestedFix}</p>
          </div>

          <div className="flex items-center gap-3 flex-wrap">
            <div className="flex items-center gap-2">
              <div className="h-1.5 w-24 rounded-full bg-border-hairline overflow-hidden">
                <div
                  className="h-full bg-accent rounded-full"
                  style={{ width: `${Math.round(diagnosis.confidence * 100)}%` }}
                />
              </div>
              <span className="text-xs text-text-mute">
                Confidence {Math.round(diagnosis.confidence * 100)}%
              </span>
            </div>
            <span className="text-[10px] font-mono text-text-mute bg-border-hairline/50 px-2 py-0.5 rounded">
              via {diagnosis.provider}
            </span>
          </div>

          {/* Evidence: generator ne jin log lines pe diagnosis base ki.
              Har chunk pe source badge hai — vector / keyword / hybrid (RRF fused). */}
          {diagnosis.evidence?.length > 0 && (
            <div>
              <p className="text-[11px] font-semibold uppercase tracking-wider text-text-mute mb-2">
                Evidence ({diagnosis.evidence.length} retrieved log chunks)
              </p>
              <div className="space-y-2">
                {diagnosis.evidence.map((chunk) => (
                  <details key={chunk.chunkId} className="rounded-lg border border-border-hairline bg-background/60">
                    <summary className="px-3 py-2 cursor-pointer flex items-center gap-2 flex-wrap text-xs">
                      <span className={`px-1.5 py-0.5 rounded font-medium ${SOURCE_STYLES[chunk.source]}`}>
                        {chunk.source}
                      </span>
                      <span className="font-mono text-text-mute">
                        lines {chunk.startLine}–{chunk.endLine}
                      </span>
                      <span className="text-text-mute truncate max-w-md">
                        {chunk.content.split('\n')[0]}
                      </span>
                    </summary>
                    <pre className="px-3 pb-3 pt-1 text-[11px] font-mono text-text-ink/80 whitespace-pre-wrap break-all overflow-x-auto">
                      {chunk.content}
                    </pre>
                  </details>
                ))}
              </div>
            </div>
          )}
        </>
      )}
    </div>
  );
}
