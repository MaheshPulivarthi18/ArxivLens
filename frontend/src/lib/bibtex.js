// The one BibTeX builder (design FE-4 › B-UI addendum §2). Plain ESM, no JSX. It writes only fields the API returns:
// author only from the optional `authors` (ADR-0025), no primaryClass, and a year from the optional `published_year`,
// else from the arXiv ID itself, else none.
import { citationState } from './citations';

const baseId = (id) => String(id ?? '').trim().replace(/v\d+$/, '');

// First-version year from the arXiv ID: "2401.01234" → 2024, "cs/0601001" → 2006 (YY ≥ 91 → 19YY); else null.
export function arxivYear(id) {
  const s = baseId(id);
  const m = s.match(/^(\d{2})(\d{2})\.\d{4,5}$/) || s.match(/^[a-z-]+(?:\.[A-Za-z-]+)?\/(\d{2})(\d{2})\d{3}$/);
  if (!m || Number(m[2]) < 1 || Number(m[2]) > 12) return null;
  const yy = Number(m[1]);
  return yy >= 91 ? 1900 + yy : 2000 + yy;
}

// "arxiv" + the ID without its version and punctuation: stable on every call. Empty ID → null.
export function bibKey(id) {
  const s = baseId(id).replace(/[^A-Za-z0-9]/g, '');
  return s ? `arxiv${s}` : null;
}

const ESCAPES = { '\\': '\\textbackslash{}', '{': '\\{', '}': '\\}', '&': '\\&', '%': '\\%', $: '\\$', '#': '\\#', _: '\\_' };
export const bibEscape = (s) => String(s).replace(/[\\{}&%$#_]/g, (c) => ESCAPES[c]);

// BibTeX splits author lists on a top-level " and ", so a name containing the word is braced to stay one author.
const bibName = (n) => {
  const e = bibEscape(n);
  return /\band\b/i.test(e) ? `{${e}}` : e;
};

// `authors` (ADR-0025): an array of names in arXiv order, or absent when unknown. Anything else → no names.
const authorNames = (cit) =>
  Array.isArray(cit?.authors) ? cit.authors.map((n) => String(n ?? '').trim()).filter(Boolean) : [];

const hasAuthors = (cit) => authorNames(cit).length > 0;

// `published_year` (ADR-0025) wins when it is an integer from 1991 (arXiv's first year) on; else the ID's year.
const entryYear = (cit, id) => {
  const y = cit?.published_year;
  return Number.isInteger(y) && y >= 1991 ? y : arxivYear(id);
};

// One @misc entry (arXiv's own export form), or null when the citation has no usable ID.
export function bibEntry(cit) {
  const key = bibKey(cit?.arxiv_id);
  if (!key) return null;
  const id = String(cit.arxiv_id).trim();
  const year = entryYear(cit, id);
  const title = String(cit.title ?? '').trim();
  const names = authorNames(cit);
  const fields = [
    title && `  title = {${bibEscape(title)}}`,
    names.length > 0 && `  author = {${names.map(bibName).join(' and ')}}`,
    `  eprint = {${id}}`,
    '  archivePrefix = {arXiv}',
    year && `  year = {${year}}`,
    `  url = {https://arxiv.org/abs/${id}}`,
  ].filter(Boolean);
  return `@misc{${key},\n${fields.join(',\n')}\n}`;
}

export const BIB_HEADER = '% ArxivLens export; see each url.';
export const BIB_HEADER_NO_AUTHOR =
  '% ArxivLens export. Some entries have no author: ArxivLens had no author data for them; see each url.';

// The citations the answer shows (a written answer shows only supported ones, ADR-0019; quoted or absent kind → all),
// one entry per arxiv_id in first-seen order. → { text, count }
export function bibFile(citations, { answerKind } = {}) {
  const shown = (citations || []).filter(
    (c) => answerKind !== 'synthesized' || citationState(c).kind === 'supported',
  );
  const seen = new Set();
  const kept = [];
  for (const c of shown) {
    const key = bibKey(c.arxiv_id);
    if (!key || seen.has(key)) continue;
    seen.add(key);
    kept.push(c);
  }
  const header = kept.every(hasAuthors) ? BIB_HEADER : BIB_HEADER_NO_AUTHOR;
  return { text: `${header}\n\n${kept.map(bibEntry).join('\n\n')}\n`, count: kept.length };
}

const pad = (n) => String(n).padStart(2, '0');

// "arxivlens-20261128-142530.bib", local time.
export function bibFilename(d = new Date()) {
  const date = `${d.getFullYear()}${pad(d.getMonth() + 1)}${pad(d.getDate())}`;
  return `arxivlens-${date}-${pad(d.getHours())}${pad(d.getMinutes())}${pad(d.getSeconds())}.bib`;
}
