import { useState } from 'react'
import { Download, X } from 'lucide-react'
import { post } from '../api/client'
import type { ExportResult } from '../types'

interface Props {
  onClose: () => void
}

function FormatOption({ title, desc, selected, onClick }: {
  title: string
  desc: string
  selected: boolean
  onClick: () => void
}) {
  return (
    <div
      onClick={onClick}
      className={`cursor-pointer border p-4 rounded-xl flex gap-3 transition-all ${
        selected ? 'bg-k-accent/10 border-k-accent/50' : 'bg-k-surface border-k-line hover:border-k-line-strong'
      }`}
    >
      <div className={`mt-0.5 w-4 h-4 rounded-full border flex items-center justify-center shrink-0 ${
        selected ? 'border-k-accent' : 'border-k-line-strong'
      }`}>
        {selected && <div className="w-2 h-2 bg-k-accent rounded-full"></div>}
      </div>
      <div>
        <div className={`font-medium text-sm mb-1 ${selected ? 'text-k-accent' : 'text-k-ink2'}`}>{title}</div>
        <div className="text-xs text-k-ink4">{desc}</div>
      </div>
    </div>
  )
}

export default function ExportModal({ onClose }: Props) {
  const [format, setFormat] = useState('guide')
  const [loading, setLoading] = useState(false)
  const [result, setResult] = useState<ExportResult | null>(null)
  const [error, setError] = useState('')

  const handleExport = async () => {
    setLoading(true)
    setError('')
    try {
      const res = await post<ExportResult>('/export', { format })
      setResult(res)
    } catch (err) {
      setError(err instanceof Error ? err.message : '导出失败，请重试')
    } finally {
      setLoading(false)
    }
  }

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center p-4 bg-k-bg/60 backdrop-blur-sm">
      <div className="bg-k-bg border border-k-line rounded-2xl w-full max-w-lg shadow-2xl">
        <div className="flex items-center justify-between p-5 border-b border-k-line/80">
          <h2 className="text-lg font-medium text-k-ink flex items-center gap-2">
            <Download className="w-5 h-5 text-k-accent" /> 多格式数据导出
          </h2>
          <button onClick={onClose} className="text-k-ink4 hover:text-k-ink2"><X className="w-5 h-5" /></button>
        </div>
        <div className="p-6 space-y-6">
          {result ? (
            <div className="space-y-3">
              <p className="text-k-ok text-sm font-medium">导出成功</p>
              <p className="text-k-ink4 text-xs">文件路径: {result.file_path}</p>
              <pre className="bg-k-surface border border-k-line rounded-lg p-4 text-xs text-k-ink2 max-h-64 overflow-auto whitespace-pre-wrap">
                {result.content.slice(0, 2000)}
                {result.content.length > 2000 && '\n...'}
              </pre>
            </div>
          ) : (
            <div className="space-y-3">
              <FormatOption title="个人学习指南 (Study Guide)" desc="按前置知识排序，包含练习题和你的薄弱点提示" selected={format === 'guide'} onClick={() => setFormat('guide')} />
              <FormatOption title="技术博客 (Blog Post)" desc="叙事流排版：提出问题 -> 原理分析 -> 关键洞察" selected={format === 'blog'} onClick={() => setFormat('blog')} />
              <FormatOption title="新人入职文档 (Onboarding Doc)" desc="输出团队上下文、核心规范与常见避坑 Checklist" selected={format === 'onboarding'} onClick={() => setFormat('onboarding')} />
              {error && <p role="alert" className="text-sm text-k-hot">导出失败：{error}</p>}
            </div>
          )}
        </div>
        <div className="p-5 border-t border-k-line/80 flex justify-between items-center bg-k-surface/30 rounded-b-2xl">
          <span className="text-xs font-mono text-k-ink4">kg export --format {format}</span>
          <div className="flex gap-3">
            <button onClick={onClose} className="px-4 py-2 text-sm text-k-ink3 hover:text-k-ink">
              {result ? '关闭' : '取消'}
            </button>
            {!result && (
              <button
                onClick={handleExport}
                disabled={loading}
                className="px-4 py-2 bg-k-accent hover:bg-k-accent disabled:opacity-50 text-k-accent-contrast rounded-lg text-sm font-medium transition-colors"
              >
                {loading ? '导出中...' : '执行导出'}
              </button>
            )}
          </div>
        </div>
      </div>
    </div>
  )
}
