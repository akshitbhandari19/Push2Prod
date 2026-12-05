// ============================================================
// generate.ts — Generation stage: retrieved evidence → diagnosis
//
// Retrieval aur generation do alag stages hain — isliye ye bhi ek chhota
// interface hai. Do implementations:
//
//   - HeuristicDiagnosisGenerator (fallback, hamesha available):
//     Error patterns pe rule-based diagnosis. API key nahi hai toh bhi
//     service kaam karti hai, aur output grounded hota hai (sirf evidence
//     text mein mile hue patterns pe base). Confidence pattern strength se aata hai.
//
//   - OpenAIDiagnosisGenerator: evidence chunks ko numbered context bana ke
//     LLM se structured JSON (rootCause / suggestedFix / confidence) mangta hai.
//     Prompt mein explicit instruction hai ki evidence ke bahar kuch invent
//     na kare — citations UI mein dikhte hain, hallucination turant pakda jata hai.
//
// Factory env se chunta hai: OPENAI_API_KEY hai toh LLM, warna heuristic.
// ============================================================

import type { DiagnosisEvidence } from '@push2prod/contracts';

export interface GeneratedDiagnosis {
  rootCause: string;
  suggestedFix: string;
  /** 0..1 */
  confidence: number;
}

export interface DiagnosisGenerator {
  readonly name: string;
  generate(query: string, evidence: DiagnosisEvidence[]): Promise<GeneratedDiagnosis>;
}

function clampConfidence(value: unknown, fallback: number): number {
  if (typeof value !== 'number' || Number.isNaN(value)) return fallback;
  return Math.min(1, Math.max(0, value));
}

// ----------------------------------------------------------------------------
// Heuristic fallback generator (deterministic, offline)
// ----------------------------------------------------------------------------

interface HeuristicRule {
  pattern: RegExp;
  confidence: number;
  rootCause: (match: RegExpExecArray, evidenceSummary: string) => string;
  suggestedFix: (match: RegExpExecArray) => string;
}

const firstErrorLine = (evidence: DiagnosisEvidence[]): string => {
  for (const chunk of evidence) {
    const line = chunk.content
      .split('\n')
      .find((l) => /(error|failed|exception|Cannot find|not found)/i.test(l));
    if (line) return line.trim();
  }
  return evidence[0]?.content.split('\n')[0]?.trim() ?? 'Unknown build error';
};

const HEURISTIC_RULES: HeuristicRule[] = [
  {
    pattern: /(out of memory|heap out of memory|OOM|Killed|exit code 137|SIGKILL)/i,
    confidence: 0.85,
    rootCause: () =>
      'Build process memory limit exceed ho gayi (OOM Killer — exit code 137). '
      + 'Compiler (Next.js/V8) free-tier EC2 ki 1GB RAM + cgroup limit se zyada kha raha tha.',
    suggestedFix: () =>
      'BUILD_MEMORY_LIMIT badhao ya swap increase karo; NEXT_CPU_COUNT=1 rakhke single-worker build '
      + 'chalao aur NODE_OPTIONS="--max-old-space-size=1536" set karo taaki heap swap use kare.',
  },
  {
    pattern: /Cannot find module ['"]([^'"]+)['"]/i,
    confidence: 0.9,
    rootCause: (m) => `Module "${m[1]}" resolve nahi ho raha — dependency missing hai ya path alias galat hai.`,
    suggestedFix: (m) =>
      `"${m[1]}" install karo (package hai toh), ya path alias (tsconfig paths / vite alias) verify karo `
      + 'ki target file repo mein exist karti hai.',
  },
  {
    pattern: /(ERR_MODULE_NOT_FOUND|Module not found:?)\s*['"]?([^\s'"]+)?/i,
    confidence: 0.85,
    rootCause: (m) => `Runtime resolution fail: "${m[2] ?? 'unknown module'}" node_modules mein nahi mili.`,
    suggestedFix: () =>
      'package.json mein dependency declare hai ya nahi check karo; agar lockfile purana hai toh '
      + 'pnpm install fresh chalao (build-runner cache stale ho sakta hai).',
  },
  {
    pattern: /(SyntaxError|Parsing error|Unexpected token)[^\n]*/i,
    confidence: 0.8,
    rootCause: (m) => `Syntax/parse error build fail kar raha hai: ${m[0].slice(0, 120)}`,
    suggestedFix: () =>
      'Error mein di gayi file:line pe syntax check karo — stray character, mismatch brace, '
      + 'ya unsupported syntax (galat Node/target version) common causes hain.',
  },
  {
    pattern: /(ENOENT|no such file or directory)[^\n]*/i,
    confidence: 0.8,
    rootCause: (m) => `Required file/directory build environment mein missing hai: ${m[0].slice(0, 120)}`,
    suggestedFix: () =>
      'Output directory/env file path verify karo; .gitignore mein excluded file build mein chahiye '
      + 'toh use repo mein commit karo ya build command se generate karo.',
  },
  {
    pattern: /(EACCES|permission denied)/i,
    confidence: 0.75,
    rootCause: () => 'Permission denied — build-runner container ko file/directory access nahi mila.',
    suggestedFix: () =>
      'Shell scripts ko executable (chmod +x) karo; outputDir permissions aur rootDir path '
      + 'container ke andar sahi hain ya nahi verify karo.',
  },
  {
    pattern: /(Type error|TypeError)[^\n]*/i,
    confidence: 0.7,
    rootCause: (m) => `TypeScript type error: ${m[0].slice(0, 150)}`,
    suggestedFix: () =>
      'Error mein batayi gayi file pe type mismatch fix karo; agar third-party types hain toh '
      + '@types package install karo. `next build` type-check skip karna last resort hai.',
  },
  {
    pattern: /(fetch failed|ENOTFOUND|ETIMEDOUT|network|registry)/i,
    confidence: 0.65,
    rootCause: () => 'Network/registry unreachable — dependencies download nahi ho payi (npm registry ya git host).',
    suggestedFix: () =>
      'Build-runner ka outbound network check karo (npm registry/GitHub reachable hai?). '
      + 'Transient ho toh redeploy karo; baar-baar ho toh registry mirror configure karo.',
  },
];

export class HeuristicDiagnosisGenerator implements DiagnosisGenerator {
  readonly name = 'fallback:heuristic';

  async generate(query: string, evidence: DiagnosisEvidence[]): Promise<GeneratedDiagnosis> {
    const haystack = `${query}\n${evidence.map((e) => e.content).join('\n')}`;

    for (const rule of HEURISTIC_RULES) {
      const match = rule.pattern.exec(haystack);
      if (match) {
        return {
          rootCause: rule.rootCause(match, firstErrorLine(evidence)),
          suggestedFix: rule.suggestedFix(match),
          confidence: rule.confidence,
        };
      }
    }

    // Koi known pattern nahi mila — evidence ki first error line se grounded fallback
    return {
      rootCause: `Build fail hua. Sabse relevant log line: "${firstErrorLine(evidence)}"`,
      suggestedFix:
        'Upar di gayi log lines (lines '
        + `${evidence[0]?.startLine ?? '?'}–${evidence[0]?.endLine ?? '?'}`
        + ') padho — error wahi se shuru hua hai. Agar pattern baar-baar aaye toh use is diagnosis '
        + 'mein naye heuristic rule ke liye candidate samjho.',
      confidence: 0.35,
    };
  }
}

// ----------------------------------------------------------------------------
// OpenAI LLM generator (plain fetch, no SDK dependency)
// ----------------------------------------------------------------------------

export interface OpenAIGeneratorOptions {
  apiKey: string;
  model?: string;
  baseUrl?: string;
}

export class OpenAIDiagnosisGenerator implements DiagnosisGenerator {
  readonly name: string;
  private readonly apiKey: string;
  private readonly model: string;
  private readonly baseUrl: string;

  constructor(options: OpenAIGeneratorOptions) {
    this.apiKey = options.apiKey;
    this.model = options.model ?? 'gpt-4o-mini';
    this.baseUrl = options.baseUrl ?? 'https://api.openai.com/v1';
    this.name = `openai:${this.model}`;
  }

  async generate(query: string, evidence: DiagnosisEvidence[]): Promise<GeneratedDiagnosis> {
    const context = evidence
      .map(
        (chunk, i) =>
          `[Evidence ${i + 1} | source lines ${chunk.startLine}-${chunk.endLine} | via ${chunk.source}]\n${chunk.content}`,
      )
      .join('\n\n---\n\n');

    const response = await fetch(`${this.baseUrl}/chat/completions`, {
      method: 'POST',
      headers: {
        'Content-Type': 'application/json',
        Authorization: `Bearer ${this.apiKey}`,
      },
      body: JSON.stringify({
        model: this.model,
        temperature: 0.2, // diagnosis factual honi chahiye, creative nahi
        response_format: { type: 'json_object' },
        messages: [
          {
            role: 'system',
            content:
              'You are a build-failure diagnosis assistant for a frontend deployment platform. '
              + 'Diagnose ONLY from the provided log evidence. Never invent files, modules, or errors '
              + 'that are not in the evidence. Respond with JSON only: '
              + '{"rootCause": string, "suggestedFix": string, "confidence": number 0..1}.',
          },
          {
            role: 'user',
            content: `Build error summary:\n${query}\n\nRetrieved log evidence:\n${context}`,
          },
        ],
      }),
    });

    if (!response.ok) {
      const detail = await response.text().catch(() => '');
      throw new Error(`Diagnosis LLM API failed (${response.status}): ${detail.slice(0, 200)}`);
    }

    const data = (await response.json()) as {
      choices?: { message?: { content?: string } }[];
    };
    const raw = data.choices?.[0]?.message?.content ?? '';
    const jsonMatch = raw.match(/\{[\s\S]*\}/);
    if (!jsonMatch) {
      throw new Error('Diagnosis LLM returned no JSON object');
    }

    const parsed = JSON.parse(jsonMatch[0]) as {
      rootCause?: unknown;
      suggestedFix?: unknown;
      confidence?: unknown;
    };

    return {
      rootCause: typeof parsed.rootCause === 'string' && parsed.rootCause.trim()
        ? parsed.rootCause
        : 'LLM ne root cause specify nahi kiya',
      suggestedFix: typeof parsed.suggestedFix === 'string' && parsed.suggestedFix.trim()
        ? parsed.suggestedFix
        : 'Evidence log lines manually review karo',
      confidence: clampConfidence(parsed.confidence, 0.5),
    };
  }
}

// ----------------------------------------------------------------------------
// Factory
// ----------------------------------------------------------------------------

/** Env se generator chuno: OPENAI_API_KEY hai toh LLM, warna heuristic fallback. */
export function createDiagnosisGeneratorFromEnv(
  env: NodeJS.ProcessEnv = process.env,
): DiagnosisGenerator {
  const apiKey = env.OPENAI_API_KEY;
  const forced = env.DIAGNOSIS_PROVIDER?.toLowerCase();
  if (apiKey && forced !== 'heuristic') {
    return new OpenAIDiagnosisGenerator({
      apiKey,
      model: env.OPENAI_CHAT_MODEL || undefined,
      baseUrl: env.OPENAI_BASE_URL || undefined,
    });
  }
  return new HeuristicDiagnosisGenerator();
}
