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

// Explicit temporary allowlist for sub-views mounted by a parent view until Wave 3 router unification.
const ALLOWED_SUBVIEW_IMPORTS = new Map([
  ['TopicExplorerView.tsx', new Set(['DomainDetailView.tsx'])],
])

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

/**
 * Strip single-line and block comments while preserving line numbers (newlines kept intact).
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

const violations = []

// ---------------------------------------------------------------------------
// Rule 1: Zero imports from views/* inside any other views/*
//         (except explicit Wave-3 sub-view allowlist)
// ---------------------------------------------------------------------------
const viewFiles = walkFiles(VIEWS_DIR)
const referencedSubViews = new Set()

for (const viewFile of viewFiles) {
  const viewName = path.basename(viewFile)
  const allowedTargets = ALLOWED_SUBVIEW_IMPORTS.get(viewName) ?? new Set()
  const content = fs.readFileSync(viewFile, 'utf8')
  for (const { specifier, line } of extractImports(content)) {
    const resolved = resolveRelativeImport(viewFile, specifier)
    if (!resolved) continue
    if (path.dirname(resolved) === VIEWS_DIR || resolved.startsWith(VIEWS_DIR + path.sep)) {
      const targetName = path.basename(resolved)
      if (allowedTargets.has(targetName)) {
        referencedSubViews.add(targetName)
      } else {
        violations.push(
          `${rel(viewFile)}:${line}: view-to-view import "${specifier}" is forbidden (move shared code to src/components/ or src/lib/)`,
        )
      }
    }
  }
}

// ---------------------------------------------------------------------------
// Rule 2: Zero orphan files in web/src/views/
//         Every view file must be imported by App.tsx, lib/modules.ts, or an
//         explicitly allowlisted parent view.
// ---------------------------------------------------------------------------
const entryRegistries = [
  path.join(SRC_DIR, 'App.tsx'),
  path.join(SRC_DIR, 'lib', 'modules.ts'),
]
const registeredViews = new Set(referencedSubViews)

for (const regFile of entryRegistries) {
  if (!fs.existsSync(regFile)) continue
  const content = fs.readFileSync(regFile, 'utf8')
  for (const { specifier } of extractImports(content)) {
    const resolved = resolveRelativeImport(regFile, specifier)
    if (resolved && (path.dirname(resolved) === VIEWS_DIR || resolved.startsWith(VIEWS_DIR + path.sep))) {
      registeredViews.add(path.basename(resolved))
    }
  }
}

for (const viewFile of viewFiles) {
  const viewName = path.basename(viewFile)
  if (!registeredViews.has(viewName)) {
    violations.push(
      `${rel(viewFile)}:1: orphan view file — not imported by src/App.tsx, src/lib/modules.ts, or an allowlisted parent view`,
    )
  }
}

// ---------------------------------------------------------------------------
// Rule 3: ZERO raw fetch() calls outside web/src/api/
//         All HTTP/SSE transport must go through src/api/client.ts or src/api/sse.ts.
// ---------------------------------------------------------------------------
const API_DIR = path.join(SRC_DIR, 'api')
const allSrcFiles = walkFiles(SRC_DIR)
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

if (violations.length > 0) {
  console.error(`arch-check failed with ${violations.length} violation(s):`)
  for (const v of violations) {
    console.error(`  ${v}`)
  }
  process.exit(1)
}

console.log(`arch-check passed (${viewFiles.length} views, ${allSrcFiles.length} src files verified, 0 violations).`)
