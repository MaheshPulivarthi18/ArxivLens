import { describe, it, expect } from 'vitest';
import { arxivYear, bibKey, bibEntry, bibFile, bibFilename, bibEscape, BIB_HEADER, BIB_HEADER_NO_AUTHOR } from './bibtex';
import { authoredCitation, supportedCitation, unsupportedCitation, unverifiedCitation } from '../test/fixtures';

// A citation without key k, as the API sends it when the value is unknown (omitempty).
const without = (o, k) => Object.fromEntries(Object.entries(o).filter(([x]) => x !== k));

// B-UI AC4/AC5 (design FE-4 › B-UI addendum §2).
describe('bibtex', () => {
  it('year comes from the arXiv ID only', () => {
    expect(arxivYear('2401.01234')).toBe(2024);
    expect(arxivYear('2401.01234v3')).toBe(2024);
    expect(arxivYear('cs/0601001')).toBe(2006);
    expect(arxivYear('hep-th/9901001')).toBe(1999);
    for (const bad of ['', undefined, 'abc', '2413.01234', '12345']) expect(arxivYear(bad)).toBeNull();
  });

  it('keys are stable: "arxiv" + ID without version and punctuation', () => {
    expect(bibKey('2401.01234')).toBe('arxiv240101234');
    expect(bibKey('2401.01234v2')).toBe('arxiv240101234');
    expect(bibKey('cs/0601001')).toBe('arxivcs0601001');
    expect(bibKey('')).toBeNull();
    expect(bibEntry(supportedCitation)).toBe(bibEntry({ ...supportedCitation }));
  });

  it('writes an @misc entry with eprint, archivePrefix, year and url, and nothing invented', () => {
    expect(bibEntry(supportedCitation)).toBe(
      '@misc{arxiv240101234,\n  title = {Grounded Retrieval for Scientific QA},\n  eprint = {2401.01234},\n' +
        '  archivePrefix = {arXiv},\n  year = {2024},\n  url = {https://arxiv.org/abs/2401.01234}\n}',
    );
    const odd = bibEntry({ ...supportedCitation, arxiv_id: 'nope', title: '' });
    expect(odd).not.toMatch(/year|title|author|primaryClass|2026/);
    expect(bibEntry({ ...supportedCitation, arxiv_id: '' })).toBeNull();
  });

  it('escapes { } & % $ # _ and backslash in titles', () => {
    expect(bibEscape('A {b} & 5% $x #1 a_b \\c')).toBe('A \\{b\\} \\& 5\\% \\$x \\#1 a\\_b \\textbackslash{}c');
    expect(bibEntry({ ...supportedCitation, title: 'R&D_50%' })).toContain('title = {R\\&D\\_50\\%}');
  });

  it('one entry per paper; a written answer exports supported citations only', () => {
    const cits = [supportedCitation, { ...supportedCitation, marker: 2 }, unsupportedCitation, { ...supportedCitation, marker: 4 }];
    const quoted = bibFile(cits, { answerKind: 'quoted' });
    expect(quoted.count).toBe(2);
    expect(quoted.text.match(/@misc\{arxiv240101234,/g)).toHaveLength(1);
    expect(quoted.text).toContain('@misc{arxiv240205678,');
    expect(quoted.text).not.toMatch(/\bauthor\s*=|primaryClass/);
    expect(bibFile(cits).count).toBe(2);
    const written = bibFile([...cits, unverifiedCitation], { answerKind: 'synthesized' });
    expect(written.count).toBe(1);
    expect(written.text).not.toMatch(/arxiv240205678|arxiv240309999/);
  });

  // B-CITE AC4 (ADR-0025): optional `authors` and `published_year`.
  it('writes author joined with " and " and year from published_year', () => {
    expect(bibEntry(authoredCitation)).toBe(
      '@misc{arxiv240101234,\n  title = {Grounded Retrieval for Scientific QA},\n' +
        '  author = {Ada Lovelace and Alan Turing},\n  eprint = {2401.01234},\n' +
        '  archivePrefix = {arXiv},\n  year = {2017},\n  url = {https://arxiv.org/abs/2401.01234}\n}',
    );
  });

  it('escapes BibTeX specials in author names and braces a name holding the word "and"', () => {
    const e = bibEntry({ ...authoredCitation, authors: ['Smith & Sons', 'J_Doe', 'Barnes and Noble Lab'] });
    expect(e).toContain('author = {Smith \\& Sons and J\\_Doe and {Barnes and Noble Lab}}');
  });

  it('writes no author line when authors is absent, empty, blank or not an array', () => {
    const noAuthors = without(authoredCitation, 'authors');
    for (const authors of [undefined, null, [], ['', '  '], 'Ada Lovelace', { 0: 'Ada' }, 3]) {
      const c = authors === undefined ? noAuthors : { ...authoredCitation, authors };
      expect(bibEntry(c)).not.toMatch(/\bauthor\s*=/);
    }
  });

  it('falls back to the arXiv ID year unless published_year is an integer >= 1991; the API year wins', () => {
    const noYear = without(authoredCitation, 'published_year');
    expect(bibEntry(noYear)).toContain('year = {2024}');
    for (const published_year of [0, 1990, null, '2017', 2017.5, NaN]) {
      expect(bibEntry({ ...authoredCitation, published_year })).toContain('year = {2024}');
    }
    expect(bibEntry({ ...authoredCitation, published_year: 1991 })).toContain('year = {1991}');
    expect(bibEntry({ ...authoredCitation, arxiv_id: '2401.01234' })).toContain('year = {2017}');
    expect(bibEntry({ ...authoredCitation, arxiv_id: 'nope', published_year: 0 })).not.toMatch(/year/);
    expect(bibEntry({ ...authoredCitation, arxiv_id: 'nope' })).toContain('year = {2017}');
  });

  it('the header says some entries have no author only when one does', () => {
    const all = bibFile([authoredCitation, { ...unsupportedCitation, authors: ['Grace Hopper'] }]);
    expect(all.text.startsWith(`${BIB_HEADER}\n\n`)).toBe(true);
    expect(all.text).not.toMatch(/no author/);
    const some = bibFile([authoredCitation, unsupportedCitation]);
    expect(some.text.startsWith(`${BIB_HEADER_NO_AUTHOR}\n\n`)).toBe(true);
    expect(some.text).toContain('Some entries have no author: ArxivLens had no author data for them');
    expect(bibFile([supportedCitation]).text.startsWith(BIB_HEADER_NO_AUTHOR)).toBe(true);
    // A written answer exports supported citations only, so a dropped author-less one doesn't trigger the note.
    const written = bibFile([authoredCitation, unsupportedCitation], { answerKind: 'synthesized' });
    expect(written.text.startsWith(`${BIB_HEADER}\n\n`)).toBe(true);
  });

  it('filename is arxivlens-YYYYMMDD-HHMMSS.bib in local time', () => {
    expect(bibFilename(new Date(2026, 10, 8, 4, 5, 6))).toBe('arxivlens-20261108-040506.bib');
  });
});
