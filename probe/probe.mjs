// Runs inside the sandbox, beside the project. Input: [{"file": "./dist/index.js", "make": "new m.Client(...)"}].
// Output: every function found in the module, or in the object that "make" builds: its path, parameters and source.
import { createRequire } from 'node:module';
import { pathToFileURL } from 'node:url';
import { resolve } from 'node:path';
import { gzipSync } from 'node:zlib';

const found = [];
const errors = [];

function params(src) {
  src = src.replace(/^(?:async\s+)?(?:function\s*\*?\s*)?[\w$#[\].'"]*\s*/, '');
  if (src[0] !== '(') return /^([\w$]+)\s*=>/.exec(src)?.[1] ?? '';
  let depth = 0, quote = '';
  for (let i = 0; i < src.length; i++) {
    const c = src[i];
    if (quote) { if (c === quote && src[i - 1] !== '\\') quote = ''; continue; }
    if (c === '"' || c === "'" || c === '`') quote = c;
    if (c === '(' || c === '{' || c === '[') depth++;
    if (c === ')' || c === '}' || c === ']') { if (--depth === 0) return src.slice(1, i); }
  }
  return '';
}

function arrow(src) {
  const m = /^(?:async\s*)?([\w$]+)\s*=>/.exec(src);
  return m && m[1] !== 'async' ? m[1] : params(src.replace(/^async\s*(?=\()/, ''));
}

function look(i, path, v, depth, seen) {
  if (v === null || (typeof v !== 'function' && typeof v !== 'object') || seen.has(v) || found.length > 600) return;
  seen.add(v);
  if (v.constructor?.name === 'Stripe' && depth > 0) return; // the provider's own library, not this project's code
  if (typeof v === 'function') {
    const src = Function.prototype.toString.call(v);
    if (src.includes('[native code]')) return;
    if (/^class\b/.test(src)) {
      const at = src.search(/(^|[\s;{}])constructor\s*\(/);
      let p = v, ctor = at < 0 ? '' : params(src.slice(src.indexOf('constructor', at)));
      if (at < 0 && Object.getPrototypeOf(v)?.prototype) {
        p = Object.getPrototypeOf(v);
        const s = Function.prototype.toString.call(p), k = s.search(/(^|[\s;{}])constructor\s*\(/);
        if (k >= 0) ctor = params(s.slice(s.indexOf('constructor', k)));
      }
      const c = at < 0 ? '' : src.slice(at, at + 3000);
      found.push({ i, path, cls: true, text: ctor, src: c, methods: Object.getOwnPropertyNames(v.prototype ?? {}).filter((n) => n !== 'constructor'), pays: src.slice(0, 200000) });
      return;
    }
    found.push({ i, path, text: arrow(src), src: src.slice(0, 6000) });
    if (depth > 1) return;
  }
  if (depth > 3) return;
  const names = new Set();
  for (let o = v; o && o !== Object.prototype && o !== Function.prototype; o = Object.getPrototypeOf(o)) for (const n of Object.getOwnPropertyNames(o)) names.add(n);
  for (const n of names) {
    if (/^(constructor|prototype|length|name|arguments|caller|_.*|#.*)$/.test(n) || !/^[A-Za-z$][\w$]*$/.test(n)) continue;
    let x;
    try { x = v[n]; } catch { continue; }
    look(i, path ? `${path}.${n}` : n, x, depth + 1, seen);
  }
}

const list = JSON.parse(process.argv[2]);
const seen = new Set();
for (let i = 0; i < list.length; i++) {
  try {
    const at = resolve(list[i].file);
    let m;
    try { m = await import(pathToFileURL(at).href); } catch (e) {
      try { m = createRequire(import.meta.url)(at); } catch { throw e; }
    }
    let Stripe;
    try { Stripe = (await import('stripe')).default; } catch {}
    look(i, '', list[i].make ? await new Function('m', 'Stripe', `return (${list[i].make})`)(m, Stripe) : m, 0, seen);
  } catch (e) {
    errors.push(`${list[i].file}: ${String(e?.message ?? e).slice(0, 500)}`);
  }
}
// The log of a history holds 64 KB, so the sources share a budget, and what looks like money comes first.
let left = 120000;
const money = (f) => /refund|transfer|payout|charge|pay|disburs|captur/i.test(f.path) + 2 * /\.create\(|\/v\d\/|fetch\(/.test(f.src);
for (const f of [...found].sort((a, b) => money(b) - money(a))) { f.pays = undefined; f.src = f.src.slice(0, Math.max(0, Math.min(left, 4000))); left -= f.src.length; }
process.stdout.write('\n<<pays-once:' + gzipSync(JSON.stringify({ found, errors })).toString('base64') + '>>\n', () => process.exit(0));
