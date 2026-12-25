#!/usr/bin/env node
/**
 * Zero-dependency frontend architectural invariant checks for kg-web.
 * Run via: npm run arch-check
 */
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const __dirname = path.dirname(fileURLToPath(import.meta.url))
const WEB_ROOT = path.resolve(__dirname, '..')
const SRC_DIR = path.join(WEB_ROOT, 'src')
const VIEWS_DIR = path.join(SRC_DIR, 'views')
const COMPONENTS_DIR = path.join(SRC_DIR, 'components')
const HOOKS_DIR = path.join(SRC_DIR, 'hooks')
const API_DIR = path.join(SRC_DIR, 'api')
const MARKDOWN_CANONICAL = path.join(SRC_DIR, 'components', 'k', 'Markdown.tsx')
const VITE_CONFIG_FILE = path.join(WEB_ROOT, 'vite.config.ts')

const MAX_VIEW_LINES = 750
const SOURCE_EXTS = new Set(['.ts', '.tsx', '.js', '.jsx', '.mjs', '.cjs'])

function walkFiles(dir) {
  const out = []
  if (!fs.existsSync(dir)) return out
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name)
    if (entry.isDirectory()) {
      out.push(...walkFiles(full))
    } else if (SOURCE_EXTS.has(path.extname(entry.name))) {
      out.push(full)
    }
  }
  return out.sort()
}

const REGEX_PRECEDING_KEYWORDS = new Set([
  'return', 'case', 'throw', 'in', 'of', 'typeof', 'instanceof',
  'delete', 'void', 'yield', 'await', 'new', 'else', 'do',
])

const REGEX_PRECEDING_PUNCT = new Set([
  '(', '[', '{', '=', ',', ';', ':', '!', '&', '|', '?', '~', '+', '-', '*', '%', '^', '<', '>', '\n',
])

function canStartRegex(precedingText) {
  const trimmed = precedingText.replace(/[ \t\r]+$/, '')
  if (!trimmed) return true
  const last = trimmed[trimmed.length - 1]
  if (REGEX_PRECEDING_PUNCT.has(last)) return true
  const wordMatch = trimmed.match(/([A-Za-z_$][\w$]*)$/)
  if (wordMatch && REGEX_PRECEDING_KEYWORDS.has(wordMatch[1])) return true
  return false
}

/**
 * Strip single-line and block comments while preserving line numbers (newlines kept intact),
 * respecting strings, template literals, and JavaScript/TypeScript regex literals.
 */
function stripCommentsPreserveLines(source) {
  let result = ''
  let i = 0
  const n = source.length
  let inSingle = false
  let inDouble = false
  let inTemplate = false

  while (i < n) {
    const ch = source[i]
    const next = source[i + 1]

    if (inSingle) {
      result += ch
      if (ch === '\\' && i + 1 < n) {
        result += source[i + 1]
        i += 2
        continue
      }
      if (ch === "'") inSingle = false
      i++
      continue
    }
    if (inDouble) {
      result += ch
      if (ch === '\\' && i + 1 < n) {
        result += source[i + 1]
        i += 2
        continue
      }
      if (ch === '"') inDouble = false
      i++
      continue
    }
    if (inTemplate) {
      result += ch
      if (ch === '\\' && i + 1 < n) {
        result += source[i + 1]
        i += 2
        continue
      }
      if (ch === '`') inTemplate = false
      i++
      continue
    }

    if (ch === '/' && next === '/') {
      while (i < n && source[i] !== '\n') i++
      continue
    }
    if (ch === '/' && next === '*') {
      i += 2
      while (i < n && !(source[i] === '*' && source[i + 1] === '/')) {
        if (source[i] === '\n') result += '\n'
        i++
      }
      i += 2
      continue
    }

    // Regex literal guard: consume until unescaped closing `/` (ignoring `/` inside `[...]`).
    if (ch === '/' && next !== '/' && next !== '*' && canStartRegex(result)) {
      result += ch
      i++
      let inClass = false
      while (i < n) {
        const rch = source[i]
        if (rch === '\n') break
        result += rch
        if (rch === '\\' && i + 1 < n && source[i + 1] !== '\n') {
          result += source[i + 1]
          i += 2
          continue
        }
        if (rch === '[') inClass = true
        else if (rch === ']') inClass = false
        else if (rch === '/' && !inClass) {
          i++
          while (i < n && /[a-z]/i.test(source[i])) {
            result += source[i]
            i++
          }
          break
        }
        i++
      }
      continue
    }

    if (ch === "'") inSingle = true
    else if (ch === '"') inDouble = true
    else if (ch === '`') inTemplate = true

    result += ch
    i++
  }

  return result
}

/**
 * Extract all module specifiers from static import/export and dynamic import() statements,
 * returning { specifier, line } with 1-based line numbers.
 */
function extractImports(source) {
  const cleaned = stripCommentsPreserveLines(source)
  const matches = []
  const patterns = [
    /\b(?:import|export)\s+(?:type\s+)?(?:[\s\S]*?\s+from\s+)?['"]([^'"]+)['"]/g,
    /\bimport\s*\(\s*['"]([^'"]+)['"]\s*\)/g,
  ]

  for (const re of patterns) {
    let m
    while ((m = re.exec(cleaned)) !== null) {
      const prefix = cleaned.slice(0, m.index)
      const line = prefix.split('\n').length
      matches.push({ specifier: m[1], line })
    }
  }
  return matches
}

function resolveRelativeImport(fromFile, specifier) {
  if (!specifier.startsWith('.')) return null
  const base = path.resolve(path.dirname(fromFile), specifier)
  const candidates = [
    base,
    `${base}.ts`,
    `${base}.tsx`,
    `${base}.js`,
    `${base}.jsx`,
    `${base}.mjs`,
    path.join(base, 'index.ts'),
    path.join(base, 'index.tsx'),
  ]
  for (const c of candidates) {
    if (fs.existsSync(c) && fs.statSync(c).isFile()) return c
  }
  return null
}

function rel(filePath) {
  return path.relative(WEB_ROOT, filePath).split(path.sep).join('/')
}

/**
 * Determine which feature folder a view file belongs to (if any):
 *   views/MemoryView.tsx -> owner of feature "memory"
 *   views/memory/MemoryCard.tsx -> member of feature "memory"
 */
function viewFeatureOwner(filePath) {
  const relative = path.relative(VIEWS_DIR, filePath)
  const segments = relative.split(path.sep)
  if (segments.length === 1) {
    const stem = path.basename(segments[0], path.extname(segments[0]))
    const match = stem.match(/^(.+)View$/)
    return { isTopLevel: true, feature: match ? match[1].toLowerCase() : stem.toLowerCase() }
  }
  return { isTopLevel: false, feature: segments[0].toLowerCase() }
}

const violations = []
const viewFiles = walkFiles(VIEWS_DIR)
const allSrcFiles = walkFiles(SRC_DIR)

// ---------------------------------------------------------------------------
// Rule 1: Zero cross-view imports.
//   - Top-level views/*.tsx may NEVER import another top-level views/*.tsx.
//   - Sub-modules under views/<feature>/* may ONLY be imported by their own
//     parent view (views/<Feature>View.tsx) or siblings in views/<feature>/*.
// ---------------------------------------------------------------------------
const referencedSubModules = new Set()
const referencedSupportFiles = new Set()

for (const filePath of allSrcFiles) {
  const isInsideViews = filePath.startsWith(VIEWS_DIR + path.sep)
  const importerInfo = isInsideViews ? viewFeatureOwner(filePath) : null
  const content = fs.readFileSync(filePath, 'utf8')

  for (const { specifier, line } of extractImports(content)) {
    const resolved = resolveRelativeImport(filePath, specifier)
    if (!resolved) continue
    if (
      resolved !== filePath &&
      (resolved.startsWith(COMPONENTS_DIR + path.sep) || resolved.startsWith(HOOKS_DIR + path.sep))
    ) {
      referencedSupportFiles.add(resolved)
    }
    if (!resolved.startsWith(VIEWS_DIR + path.sep)) continue
    const targetInfo = viewFeatureOwner(resolved)

    if (!targetInfo.isTopLevel) {
      // Sub-module in views/<feature>/* — allowed ONLY from owning parent view or same feature folder.
      if (importerInfo && importerInfo.feature === targetInfo.feature) {
        referencedSubModules.add(resolved)
      } else {
        violations.push(
          `${rel(filePath)}:${line}: importing private view sub-module "${specifier}" from outside its owning view is forbidden`,
        )
      }
    } else if (isInsideViews) {
      // Any view file importing another top-level view is forbidden.
      violations.push(
        `${rel(filePath)}:${line}: cross-view import "${specifier}" is forbidden (move shared code to src/components/ or src/lib/)`,
      )
    }
  }
}

// ---------------------------------------------------------------------------
// Rule 2: Zero orphan files in web/src/views/
//   - Every top-level views/*.tsx must be imported by App.tsx or lib/modules.ts.
//   - Every sub-module in views/<feature>/* must be imported by its owning view or sibling.
// ---------------------------------------------------------------------------
const entryRegistries = [
  path.join(SRC_DIR, 'App.tsx'),
  path.join(SRC_DIR, 'lib', 'modules.ts'),
]
const registeredTopLevelViews = new Set()

for (const regFile of entryRegistries) {
  if (!fs.existsSync(regFile)) continue
  const content = fs.readFileSync(regFile, 'utf8')
  for (const { specifier } of extractImports(content)) {
    const resolved = resolveRelativeImport(regFile, specifier)
    if (resolved && path.dirname(resolved) === VIEWS_DIR) {
      registeredTopLevelViews.add(path.basename(resolved))
    }
  }
}

for (const viewFile of viewFiles) {
  const info = viewFeatureOwner(viewFile)
  if (info.isTopLevel) {
    if (!registeredTopLevelViews.has(path.basename(viewFile))) {
      violations.push(
        `${rel(viewFile)}:1: orphan view file — not imported by src/App.tsx or src/lib/modules.ts`,
      )
    }
  } else if (!referencedSubModules.has(viewFile)) {
    violations.push(
      `${rel(viewFile)}:1: orphan view sub-module — not imported by its owning view or feature sibling`,
    )
  }
}

// ---------------------------------------------------------------------------
// Rule 3: ZERO raw fetch() calls outside web/src/api/
// ---------------------------------------------------------------------------
const RAW_FETCH_RE = /(?:(?<![.\w$])|\b(?:window|globalThis)\.)fetch\s*\(/g

for (const filePath of allSrcFiles) {
  if (filePath === API_DIR || filePath.startsWith(API_DIR + path.sep)) continue
  const cleaned = stripCommentsPreserveLines(fs.readFileSync(filePath, 'utf8'))
  RAW_FETCH_RE.lastIndex = 0
  let m
  while ((m = RAW_FETCH_RE.exec(cleaned)) !== null) {
    const line = cleaned.slice(0, m.index).split('\n').length
    violations.push(
      `${rel(filePath)}:${line}: raw fetch() is forbidden outside src/api/ (use src/api/client.ts or src/api/sse.ts)`,
    )
  }
}

// ---------------------------------------------------------------------------
// Rule 4: ZERO direct `react-markdown` imports outside components/k/Markdown.tsx
// ---------------------------------------------------------------------------
for (const filePath of allSrcFiles) {
  if (filePath === MARKDOWN_CANONICAL) continue
  const content = fs.readFileSync(filePath, 'utf8')
  for (const { specifier, line } of extractImports(content)) {
    if (specifier === 'react-markdown') {
      violations.push(
        `${rel(filePath)}:${line}: direct "react-markdown" import is forbidden (use src/components/k/Markdown.tsx)`,
      )
    }
  }
}

// ---------------------------------------------------------------------------
// Rule 5: Max-lines guard on view files (prevents God Views from returning)
// ---------------------------------------------------------------------------
for (const viewFile of viewFiles) {
  const lineCount = fs.readFileSync(viewFile, 'utf8').split('\n').length
  if (lineCount > MAX_VIEW_LINES) {
    violations.push(
      `${rel(viewFile)}:1: view file has ${lineCount} lines (max ${MAX_VIEW_LINES}; decompose into src/views/<feature>/ sub-modules)`,
    )
  }
}

// ---------------------------------------------------------------------------
// Rule 6: Zero references to pruned 501 / Python-only API routes in web/src/
// ---------------------------------------------------------------------------
const DEAD_API_ROUTE_RE =
  /['"`](?:\/api)?\/(?:quiz|exam|interview|rss|courses?|problems|ingest|integrate|distill|export|graph\/links|graph\/cross-domain)(?:[/?'"`$])/g

for (const filePath of allSrcFiles) {
  const cleaned = stripCommentsPreserveLines(fs.readFileSync(filePath, 'utf8'))
  DEAD_API_ROUTE_RE.lastIndex = 0
  let m
  while ((m = DEAD_API_ROUTE_RE.exec(cleaned)) !== null) {
    const line = cleaned.slice(0, m.index).split('\n').length
    violations.push(
      `${rel(filePath)}:${line}: dead legacy Python API route ${m[0]} is forbidden (Go server returns 501/404)`,
    )
  }
}

// ---------------------------------------------------------------------------
// Rule 7: Zero orphan files in web/src/components/ and web/src/hooks/
// ---------------------------------------------------------------------------
for (const supportFile of [...walkFiles(COMPONENTS_DIR), ...walkFiles(HOOKS_DIR)]) {
  if (!referencedSupportFiles.has(supportFile)) {
    violations.push(
      `${rel(supportFile)}:1: orphan component/hook — not imported by any file in src/`,
    )
  }
}

// ---------------------------------------------------------------------------
// Rule 8: Vite build output must stay decoupled from legacy agents/static
// ---------------------------------------------------------------------------
if (fs.existsSync(VITE_CONFIG_FILE)) {
  const viteCleaned = stripCommentsPreserveLines(fs.readFileSync(VITE_CONFIG_FILE, 'utf8'))
  const outDirMatch = viteCleaned.match(/\boutDir\s*:\s*['"]([^'"]+)['"]/)
  if (outDirMatch && (outDirMatch[1].includes('agents/static') || outDirMatch[1].startsWith('..'))) {
    violations.push(
      `${rel(VITE_CONFIG_FILE)}:1: build.outDir "${outDirMatch[1]}" must stay inside web/ (use "dist")`,
    )
  }
}

if (violations.length > 0) {
  console.error(`arch-check failed with ${violations.length} violation(s):`)
  for (const v of violations) {
    console.error(`  ${v}`)
  }
  process.exit(1)
}

console.log(`arch-check passed (${viewFiles.length} view modules, ${allSrcFiles.length} src files verified, max ${MAX_VIEW_LINES} lines/view, 0 violations).`)
