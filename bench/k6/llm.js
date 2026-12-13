// k6 load script for llm-serve. One script, three arrival patterns, two workloads.
//
//   k6 run -e TARGET=http://127.0.0.1:18000 -e WORKLOAD=sessions -e RATE=0.2 bench/k6/llm.js
//
// Environment variables (all optional):
//   TARGET        base URL of the router or of one llama-server   (http://127.0.0.1:18000)
//   WORKLOAD      short | sessions                                 (short)
//   SCENARIO      steady | ramp | spike                            (steady)
//   RATE          iterations per second. For "short" one iteration is one request.
//                 For "sessions" one iteration is one whole session (TURNS requests in sequence).
//   DURATION_S    length of the arrival phase in seconds           (60)
//   STREAM        1 = "stream": true, 0 = one JSON response        (1)
//   MAX_TOKENS    output tokens per request; the script also sets ignore_eos, so every
//                 request generates exactly this many tokens       (64 short, 32 sessions)
//   THINK_S       pause between the turns of a session, seconds    (1)
//   SPIKE_MULT    spike height as a multiple of RATE               (4)
//   RUN_ID        text in the unique session header; use a new value for each run so that
//                 no run can hit the KV cache of an earlier run    (random)
//   GRACEFUL_S    after the arrival phase, wait this long for running iterations;
//                 k6 then stops the rest (they appear in no metric)   (120 sessions, 60 short)
//   MAX_VUS       upper limit of concurrent iterations             (300)
//   PRE_VUS       VUs created before the start; more are added on demand, but
//                 slowly, so a low value can cause dropped iterations (50)
//   SUMMARY_OUT   path of the summary JSON                         (summary.json)
//
// Why constant *arrival* rate (open model) and not a fixed number of looping users
// (closed model): with a closed model a slow server slows the load generator too, so
// overload hides itself ("coordinated omission"). With arrival-rate executors k6 starts
// iterations on schedule whether or not earlier ones finished, like real users do.
// If k6 has no free VU, it drops the iteration and counts it in dropped_iterations.
//
// TTFT: k6 reads the whole response before the script sees it, so it cannot time
// the first SSE event. llama-server b13235 also sends the HTTP headers at once
// (~3 ms, before prefill), so http_req_waiting is NOT the time to first token.
// We use the server's own split instead: timings.predicted_ms is the time from the
// first token to the last token, so
//     TTFT = e2e (client) - predicted_ms (server)
// This keeps the client view (network, router, queue, prefill) and needs no stream
// parsing. Backends without timings (fakebackend) fall back to http_req_waiting;
// fakebackend sends its headers together with the first token, so that is correct
// there. bench/README.md has the details and the cross-check with the router histogram.
import http from 'k6/http';
import { sleep } from 'k6';
import exec from 'k6/execution';
import { SharedArray } from 'k6/data';
import { Counter, Trend } from 'k6/metrics';

const TARGET = (__ENV.TARGET || 'http://127.0.0.1:18000').replace(/\/$/, '');
const WORKLOAD = __ENV.WORKLOAD || 'short';
const SCENARIO = __ENV.SCENARIO || 'steady';
const RATE = parseFloat(__ENV.RATE || '1');
const DURATION_S = parseInt(__ENV.DURATION_S || '60', 10);
const STREAM = (__ENV.STREAM || '1') === '1';
const MAX_TOKENS = parseInt(__ENV.MAX_TOKENS || (WORKLOAD === 'sessions' ? '32' : '64'), 10);
const THINK_S = parseFloat(__ENV.THINK_S || '1');
const SPIKE_MULT = parseFloat(__ENV.SPIKE_MULT || '4');
const RUN_ID = __ENV.RUN_ID || Math.random().toString(36).slice(2, 8);
const MAX_VUS = parseInt(__ENV.MAX_VUS || '300', 10);
const GRACEFUL_S = parseInt(__ENV.GRACEFUL_S || (WORKLOAD === 'sessions' ? '120' : '60'), 10);
const PRE_VUS = Math.min(MAX_VUS, parseInt(__ENV.PRE_VUS || '50', 10));
const SUMMARY_OUT = __ENV.SUMMARY_OUT || 'summary.json';

if (WORKLOAD !== 'short' && WORKLOAD !== 'sessions') throw new Error(`WORKLOAD=${WORKLOAD}`);

// SharedArray: one copy of the data for all VUs instead of one copy per VU.
const DATA = new SharedArray(WORKLOAD, () => [JSON.parse(open(`../workloads/${WORKLOAD}.json`))]);

// ------------------------------------------------------------------ scenarios
// Rates are given per minute so that fractional rates (0.2/s = 12/min) work.
const perMin = (r) => Math.max(1, Math.round(r * 60));
const third = Math.max(1, Math.round(DURATION_S / 3));
const base = { timeUnit: '1m', preAllocatedVUs: PRE_VUS, maxVUs: MAX_VUS,
               gracefulStop: `${GRACEFUL_S}s` };
const SCENARIOS = {
  steady: { executor: 'constant-arrival-rate', rate: perMin(RATE), duration: `${DURATION_S}s`, ...base },
  ramp: { executor: 'ramping-arrival-rate', startRate: perMin(RATE * 0.1), ...base,
          stages: [{ target: perMin(RATE), duration: `${DURATION_S}s` }] },
  spike: { executor: 'ramping-arrival-rate', startRate: perMin(RATE), ...base,
           stages: [
             { target: perMin(RATE), duration: `${third}s` },
             { target: perMin(RATE * SPIKE_MULT), duration: '2s' },
             { target: perMin(RATE * SPIKE_MULT), duration: `${third}s` },
             { target: perMin(RATE), duration: '2s' },
             { target: perMin(RATE), duration: `${third}s` },
           ] },
};
if (!SCENARIOS[SCENARIO]) throw new Error(`SCENARIO=${SCENARIO}`);

export const options = {
  scenarios: { load: SCENARIOS[SCENARIO] },
  summaryTrendStats: ['avg', 'min', 'med', 'p(90)', 'p(95)', 'p(99)', 'max', 'count'],
  // We classify statuses ourselves (below). Do not let k6 count 429 as "failed".
  discardResponseBodies: false,
};

// ------------------------------------------------------------------ metrics
// All latencies in milliseconds, only for successful (2xx, complete) responses.
const ttft = new Trend('ttft_ms', true);                  // e2e - server generation time (see top)
const ttftFirst = new Trend('ttft_first_turn_ms', true);  // sessions: turn 1 (cold prefix)
const ttftFollow = new Trend('ttft_followup_ms', true);   // sessions: turns 2..N (cache can hit)
const e2e = new Trend('e2e_ms', true);                    // request sent -> last byte
const prefillMs = new Trend('server_prefill_ms', true);   // llama-server timings.prompt_ms
const prefillFollow = new Trend('server_prefill_followup_ms', true);
// One counter per outcome. "aborted" = the status was 200 but the body broke off,
// which happens when a backend dies in the middle of a stream.
const outcome = new Counter('req_outcome');                // tag outcome=ok|429|5xx|aborted|conn|other
const nOk = new Counter('req_ok');
const n429 = new Counter('req_429');
const n5xx = new Counter('req_5xx');
const nAborted = new Counter('req_aborted');
const nConn = new Counter('req_conn_error');
const nOther = new Counter('req_other');
const tokOut = new Counter('tokens_out');                  // completion tokens
const tokPrompt = new Counter('tokens_prompt');            // prompt tokens (all, cached included)
const tokCached = new Counter('tokens_cached');            // prompt tokens served from the KV cache

// ------------------------------------------------------------------ request
function parseUsage(res) {
  // Returns {completion, prompt, cached, prompt_ms, complete}. Fields that the
  // backend does not report stay undefined (fakebackend reports less).
  const out = { complete: false };
  let objs = [];
  if (STREAM) {
    let nTokens = 0;
    for (const line of res.body.split('\n')) {
      if (!line.startsWith('data: ')) continue;
      const data = line.slice(6);
      if (data === '[DONE]') { out.complete = true; continue; }
      if (data.includes('"usage"') || data.includes('"timings"')) objs.push(JSON.parse(data));
      else if (data.includes('"content"') || data.includes('"text"')) nTokens++;
    }
    out.completion = nTokens; // fallback when there is no usage
  } else {
    try { objs = [JSON.parse(res.body)]; out.complete = true; } catch (e) { return out; }
  }
  for (const o of objs) {
    if (o.usage) {
      out.completion = o.usage.completion_tokens;
      out.prompt = o.usage.prompt_tokens;
      if (o.usage.prompt_tokens_details) out.cached = o.usage.prompt_tokens_details.cached_tokens;
    }
    if (o.timings) {
      out.prompt_ms = o.timings.prompt_ms;
      out.predicted_ms = o.timings.predicted_ms;
      // timings.cache_n is the number of prompt tokens taken from the cache.
      if (o.timings.cache_n !== undefined) out.cached = o.timings.cache_n;
      if (out.prompt === undefined && o.timings.prompt_n !== undefined) out.prompt = o.timings.prompt_n + (o.timings.cache_n || 0);
    }
  }
  return out;
}

function send(messages, sessionId, turn) {
  const body = {
    model: 'qwen2.5-0.5b-instruct',
    messages,
    max_tokens: MAX_TOKENS,
    ignore_eos: true,   // llama.cpp extension: always generate exactly max_tokens
    temperature: 0,
    stream: STREAM,
  };
  if (STREAM) body.stream_options = { include_usage: true };
  const headers = { 'Content-Type': 'application/json' };
  if (sessionId) headers['X-Session-ID'] = sessionId;
  const res = http.post(`${TARGET}/v1/chat/completions`, JSON.stringify(body), { headers, timeout: '300s' });

  let kind;
  // A stream that breaks after the first bytes gives status 0 in k6 (the error is
  // raised while reading the body), but with a partial body: count it as "aborted".
  if (res.status === 0) kind = res.body && res.body.length > 0 ? 'aborted' : 'conn';
  else if (res.status === 429) kind = '429';
  else if (res.status >= 500) kind = '5xx';
  else if (res.status >= 200 && res.status < 300) kind = res.error_code ? 'aborted' : 'ok';
  else kind = 'other';

  let u = null;
  if (kind === 'ok') {
    u = parseUsage(res);
    if (STREAM && !u.complete) kind = 'aborted'; // stream ended without [DONE]
  }
  outcome.add(1, { outcome: kind });
  ({ ok: nOk, '429': n429, '5xx': n5xx, aborted: nAborted, conn: nConn, other: nOther })[kind].add(1);
  if (kind !== 'ok') return;

  e2e.add(res.timings.duration); // duration = sending + waiting + receiving
  const t = u.predicted_ms !== undefined
    ? res.timings.duration - u.predicted_ms
    : (STREAM ? res.timings.sending + res.timings.waiting : undefined);
  if (t !== undefined) {
    ttft.add(t);
    if (turn === 1) ttftFirst.add(t);
    if (turn > 1) ttftFollow.add(t);
  }
  if (u.completion !== undefined) tokOut.add(u.completion);
  if (u.prompt !== undefined) tokPrompt.add(u.prompt);
  if (u.cached !== undefined) tokCached.add(u.cached);
  if (u.prompt_ms !== undefined) {
    prefillMs.add(u.prompt_ms);
    if (turn > 1) prefillFollow.add(u.prompt_ms);
  }
}

// ------------------------------------------------------------------ iterations
export default function () {
  const d = DATA[0];
  const i = exec.scenario.iterationInTest;
  if (WORKLOAD === 'short') {
    send([{ role: 'user', content: d.prompts[i % d.prompts.length] }], null, 0);
    return;
  }
  // One session: a unique header line first (no prefix sharing between sessions),
  // then the long system prompt, then TURNS turns. Each turn resends the whole
  // history, like a chat client does. The history uses canned assistant replies.
  const sid = `${RUN_ID}-${i}`;
  const sp = i % d.system_prompts.length;
  const messages = [{ role: 'system', content: `Session ${sid}.\n${d.system_prompts[sp]}` }];
  const turns = d.user_turns[i % d.user_turns.length];
  for (let t = 0; t < turns.length; t++) {
    messages.push({ role: 'user', content: turns[t] });
    send(messages, sid, t + 1);
    messages.push({ role: 'assistant', content: d.assistant_replies[sp][t] });
    if (t < turns.length - 1 && THINK_S > 0) sleep(THINK_S);
  }
}

// ------------------------------------------------------------------ summary
export function handleSummary(data) {
  const pick = {};
  for (const [name, m] of Object.entries(data.metrics)) {
    if (m.values) pick[name] = m.values;
  }
  const summary = {
    config: { TARGET, WORKLOAD, SCENARIO, RATE, DURATION_S, STREAM, MAX_TOKENS, THINK_S, SPIKE_MULT, RUN_ID, MAX_VUS },
    test_run_duration_ms: data.state.testRunDurationMs,
    metrics: pick,
  };
  const c = (n) => (pick[n] ? pick[n].count : 0);
  const line = `ok=${c('req_ok')} 429=${c('req_429')} 5xx=${c('req_5xx')} aborted=${c('req_aborted')} ` +
    `conn=${c('req_conn_error')} other=${c('req_other')} dropped=${c('dropped_iterations')} ` +
    `ttft_p50=${pick.ttft_ms ? pick.ttft_ms.med.toFixed(1) : '-'}ms ` +
    `e2e_p99=${pick.e2e_ms ? pick.e2e_ms['p(99)'].toFixed(1) : '-'}ms\n`;
  return { stdout: line, [SUMMARY_OUT]: JSON.stringify(summary, null, 1) };
}
