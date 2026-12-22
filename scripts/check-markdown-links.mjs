#!/usr/bin/env node
// Check that relative links and #anchors in tracked Markdown files resolve.
//
// The link rules follow GitHub-flavoured Markdown: fenced code blocks, inline
// code and HTML comments are ignored; only links that point inside this
// repository are checked. Anchors are generated from headings with GitHub's
// slug rules, including the -1, -2 suffixes used for repeated headings.

import { execFileSync } from 'node:child_process';
import { existsSync, readFileSync, readdirSync, statSync } from 'node:fs';
import { dirname, isAbsolute, join, relative, resolve, sep } from 'node:path';
import { fileURLToPath } from 'node:url';

const GITHUB_SLUG_RE = /[\0-\x1F!-,\.\/:-@\[-\^`\{-~]/g;
const EXTERNAL_SCHEME = /^[a-zA-Z][a-zA-Z0-9+.-]*:/;

function blank(text) {
  return text.replace(/[^\n]/g, ' ');
}

function lineAt(text, index) {
  let line = 1;
  for (let i = 0; i < index; i++) {
    if (text.charCodeAt(i) === 10) line++;
  }
  return line;
}

export function stripFencedCode(text) {
  const lines = text.split('\n');
  let fence = null;
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i].replace(/\r$/, '');
    if (fence) {
      const closing = new RegExp(
        `^ {0,3}${fence.char === '`' ? '`' : '~'}{${fence.length},}[ \\t]*$`,
      );
      if (closing.test(line)) fence = null;
      lines[i] = '';
      continue;
    }
    const match = /^ {0,3}(`{3,}|~{3,})(.*)$/.exec(line);
    if (!match) continue;
    if (match[1][0] === '`' && match[2].includes('`')) continue;
    fence = { char: match[1][0], length: match[1].length };
    lines[i] = '';
  }
  return lines.join('\n');
}

function maskInlineCode(text) {
  return text
    .split('\n')
    .map((line) => line.replace(/(`+)([^`]*?)\1/g, (span) => blank(span)))
    .join('\n');
}

export function cleanMarkdown(text) {
  const withoutFences = stripFencedCode(text);
  const withoutComments = withoutFences.replace(/<!--[\s\S]*?-->/g, (comment) =>
    blank(comment),
  );
  return maskInlineCode(withoutComments);
}

function parseDestination(text, start) {
  let i = start;
  while (i < text.length && /\s/.test(text[i])) i++;
  if (i >= text.length) return null;

  let href;
  if (text[i] === '<') {
    i++;
    const begin = i;
    while (i < text.length && text[i] !== '>') {
      if (text[i] === '\\') i++;
      i++;
    }
    if (i >= text.length) return null;
    href = text.slice(begin, i).replace(/\\([<>\\])/g, '$1');
    i++;
  } else {
    const begin = i;
    let depth = 0;
    while (i < text.length) {
      const char = text[i];
      if (char === '\\') {
        i += 2;
        continue;
      }
      if (char === '(') {
        depth++;
      } else if (char === ')') {
        if (depth === 0) break;
        depth--;
      } else if (depth === 0 && /\s/.test(char)) {
        break;
      }
      i++;
    }
    href = text.slice(begin, i).replace(/\\([()\s])/g, '$1');
  }

  while (i < text.length && /\s/.test(text[i])) i++;
  if (i < text.length && text[i] !== ')') {
    const quote = text[i];
    if (quote === '"' || quote === "'" || quote === '(') {
      const close = quote === '(' ? ')' : quote;
      i++;
      while (i < text.length) {
        if (text[i] === '\\') {
          i += 2;
          continue;
        }
        if (text[i] === close) {
          i++;
          break;
        }
        i++;
      }
      while (i < text.length && /\s/.test(text[i])) i++;
    } else {
      while (i < text.length && text[i] !== ')') i++;
    }
  }
  if (i >= text.length || text[i] !== ')') return null;
  return { href, end: i + 1 };
}

function addLink(links, cleaned, index, href) {
  if (href === undefined || href === null) return;
  links.push({ href: href.trim(), line: lineAt(cleaned, index) });
}

function referenceDefinitions(cleaned) {
  const definitions = new Map();
  const lines = cleaned.split('\n');
  for (let i = 0; i < lines.length; i++) {
    const match = /^ {0,3}\[([^\]]+)\]:\s*(?:<([^>]+)>|(\S+))/.exec(lines[i]);
    if (!match) continue;
    const id = match[1].trim().toLowerCase().replace(/\s+/g, ' ');
    definitions.set(id, match[2] || match[3]);
    lines[i] = '';
  }
  return { definitions, body: lines.join('\n') };
}

function closingBracket(text, open, end) {
  let depth = 0;
  for (let i = open; i < end; i++) {
    const char = text[i];
    if (char === '\\') {
      i++;
    } else if (char === '[') {
      depth++;
    } else if (char === ']') {
      depth--;
      if (depth === 0) return i;
    }
  }
  return -1;
}

function referenceId(value) {
  return value.trim().toLowerCase().replace(/\s+/g, ' ');
}

function scanLinks(text, start, end, links, definitions) {
  let i = start;
  while (i < end) {
    const char = text[i];
    if (char === '\\') {
      i += 2;
      continue;
    }
    if (char !== '[') {
      i++;
      continue;
    }

    const close = closingBracket(text, i, end);
    if (close === -1) {
      i++;
      continue;
    }
    const label = text.slice(i + 1, close);
    const startOfLink = i > start && text[i - 1] === '!' ? i - 1 : i;
    const after = text[close + 1];

    if (after === '(') {
      const parsed = parseDestination(text, close + 2);
      if (parsed) {
        addLink(links, text, startOfLink, parsed.href);
        scanLinks(text, i + 1, close, links, definitions);
        i = parsed.end;
        continue;
      }
    } else if (after === '[') {
      const close2 = text.indexOf(']', close + 2);
      if (close2 !== -1) {
        const id = referenceId(text.slice(close + 2, close2) || label);
        if (definitions.has(id)) addLink(links, text, startOfLink, definitions.get(id));
        scanLinks(text, i + 1, close, links, definitions);
        i = close2 + 1;
        continue;
      }
    } else {
      const id = referenceId(label);
      if (definitions.has(id)) addLink(links, text, startOfLink, definitions.get(id));
    }

    scanLinks(text, i + 1, close, links, definitions);
    i = close + 1;
  }
}

export function extractLinks(cleaned) {
  const links = [];
  const { definitions, body } = referenceDefinitions(cleaned);
  scanLinks(body, 0, body.length, links, definitions);

  const html = /<(a|img)\b[^>]*?\b(href|src)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))/gi;
  let match;
  while ((match = html.exec(body))) {
    addLink(links, body, match.index, match[3] ?? match[4] ?? match[5]);
  }

  return links;
}

// A tag in a heading adds nothing to its anchor, but `<branch>` inside a code
// span is text, and GitHub keeps the word.
function dropTags(text) {
  const tokens = text.match(/(?<!`)(`+)(?!`).*?[^`]\1(?!`)|<[^>]*>|[^]/g) ?? [];
  return tokens.filter((token) => token === '<' || token[0] !== '<').join('');
}

export function slugify(text) {
  let value = text;
  value = value.replace(/!\[([^\]]*)\]\([^)]*\)/g, '$1');
  value = value.replace(/!\[([^\]]*)\]\[[^\]]*\]/g, '$1');
  value = value.replace(/\[([^\]]*)\]\([^)]*\)/g, '$1');
  value = value.replace(/\[([^\]]*)\]\[[^\]]*\]/g, '$1');
  value = dropTags(value);
  value = value.replace(/`+/g, '');
  value = value.replace(/(\*\*|__)(.*?)\1/g, '$2');
  value = value.replace(/\*([^*\n]+)\*/g, '$1');
  value = value.replace(/(^|[^\p{L}\p{N}])_([^_\n]+)_(?=$|[^\p{L}\p{N}])/gu, '$1$2');
  value = value.replace(/~~(.*?)~~/g, '$1');
  value = value.trim().toLowerCase();
  value = value.replace(GITHUB_SLUG_RE, '');
  return value.replace(/ /g, '-');
}

export function extractAnchors(text) {
  const lines = stripFencedCode(text).split('\n');
  const anchors = new Set();
  const seen = new Set();

  const unique = (base) => {
    if (!base) return;
    let slug = base;
    let number = 0;
    while (seen.has(slug)) {
      number++;
      slug = `${base}-${number}`;
    }
    seen.add(slug);
    anchors.add(slug);
  };

  for (let i = 0; i < lines.length; i++) {
    const line = lines[i].replace(/\r$/, '');
    const atx = /^ {0,3}(#{1,6})(?:[ \t]+(.*?))?[ \t]*$/.exec(line);
    if (atx) {
      const heading = (atx[2] ?? '').replace(/[ \t]+#+[ \t]*$/, '');
      unique(slugify(heading));
      continue;
    }
    const setext = /^ {0,3}(=+|-+)[ \t]*$/.exec(lines[i + 1]?.replace(/\r$/, '') ?? '');
    if (
      setext &&
      line.trim() &&
      !/^ {0,3}(#{1,6})([ \t]|$)/.test(line) &&
      !/^ {0,3}(`{3,}|~{3,})/.test(line) &&
      !/^ {0,3}([-*+]|\d+[.)])[ \t]+/.test(line) &&
      !/^ {0,3}>/.test(line)
    ) {
      unique(slugify(line.trim()));
      i++;
    }
  }

  const withoutFences = stripFencedCode(text);
  for (const match of withoutFences.matchAll(/<[^>]*\b(?:id|name)\s*=\s*(?:"([^"]+)"|'([^']+)')/gi)) {
    anchors.add(match[1] ?? match[2]);
  }
  return anchors;
}

function decode(value) {
  try {
    return decodeURIComponent(value);
  } catch {
    return value;
  }
}

function splitTarget(href) {
  const hash = href.indexOf('#');
  let path = hash === -1 ? href : href.slice(0, hash);
  const fragment = hash === -1 ? '' : decode(href.slice(hash + 1));
  const query = path.indexOf('?');
  if (query !== -1) path = path.slice(0, query);
  return { path: decode(path), fragment };
}

// On a case-insensitive file system (macOS, Windows) existsSync accepts
// Target.md when the file on disk is target.md, so a local run could pass a
// link that the case-sensitive Linux CI runner would reject. Walk the path
// relative to the repository root comparing each component against the
// actual directory entries, which reports the on-disk spelling on any file
// system. Targets outside the root keep the plain existsSync behaviour.
export function hasExactCase(root, targetPath, listingCache = new Map()) {
  const rel = relative(resolve(root), resolve(targetPath));
  if (!rel || rel === '..' || rel.startsWith(`..${sep}`) || isAbsolute(rel)) return true;
  let current = resolve(root);
  for (const part of rel.split(sep)) {
    if (!part || part === '.') continue;
    let entries = listingCache.get(current);
    if (!entries) {
      try {
        entries = readdirSync(current);
      } catch {
        return true;
      }
      listingCache.set(current, entries);
    }
    if (!entries.includes(part)) return false;
    current = join(current, part);
  }
  return true;
}

export function checkLinks(files, cwd = process.cwd()) {
  const problems = [];
  const anchorCache = new Map();
  const listingCache = new Map();
  let linkCount = 0;
  let fileCount = 0;

  const anchorsFor = (absolute) => {
    if (!anchorCache.has(absolute)) {
      anchorCache.set(absolute, extractAnchors(readFileSync(absolute, 'utf8')));
    }
    return anchorCache.get(absolute);
  };

  for (const file of files) {
    const source = readFileSync(resolve(cwd, file), 'utf8');
    fileCount++;
    for (const link of extractLinks(cleanMarkdown(source))) {
      const href = link.href;
      if (!href || href.startsWith('//') || EXTERNAL_SCHEME.test(href)) continue;
      linkCount++;

      const { path, fragment } = splitTarget(href);
      const targetPath =
        path === ''
          ? resolve(cwd, file)
          : path.startsWith('/')
            ? resolve(cwd, `.${path}`)
            : resolve(cwd, dirname(file), path);
      const reportPath = path.startsWith('/') ? path.slice(1) : path;

      if (!existsSync(targetPath)) {
        problems.push(
          `${file}:${link.line}: broken link: ${href} (${reportPath || '.'} does not exist)`,
        );
        continue;
      }
      if (!hasExactCase(cwd, targetPath, listingCache)) {
        problems.push(
          `${file}:${link.line}: broken link: ${href} (${reportPath || '.'} does not exist with that exact case)`,
        );
        continue;
      }
      if (!fragment) continue;

      const targetFile = statSync(targetPath).isDirectory()
        ? null
        : relative(cwd, targetPath);
      if (!targetFile) {
        problems.push(`${file}:${link.line}: broken anchor: ${href} (target is a directory)`);
        continue;
      }
      if (!anchorsFor(targetPath).has(fragment)) {
        problems.push(
          `${file}:${link.line}: broken anchor: ${href} (no #${fragment} heading in ${targetFile})`,
        );
      }
    }
  }

  return { fileCount, linkCount, problems };
}

export function trackedMarkdown(cwd = process.cwd()) {
  const output = execFileSync('git', ['ls-files', '-z', '--', '*.md'], {
    cwd,
    encoding: 'utf8',
  });
  return output.split('\0').filter(Boolean).sort();
}

function main() {
  const cwd = process.cwd();
  const files = process.argv.length > 2 ? process.argv.slice(2) : trackedMarkdown(cwd);
  const { fileCount, linkCount, problems } = checkLinks(files, cwd);

  if (problems.length) {
    for (const problem of problems) console.error(problem);
    console.error(
      `\n${problems.length} broken link${problems.length === 1 ? '' : 's'} in ${fileCount} Markdown file${fileCount === 1 ? '' : 's'}.`,
    );
    process.exitCode = 1;
    return;
  }
  console.log(
    `Checked ${linkCount} relative links in ${fileCount} Markdown files; all resolve.`,
  );
}

if (process.argv[1] && resolve(process.argv[1]) === resolve(fileURLToPath(import.meta.url))) {
  main();
}
