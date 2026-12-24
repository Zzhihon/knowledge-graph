import type { ReactNode } from 'react'

export function Empty({ children }: { children: ReactNode }) {
  return <p className="py-16 text-center text-[14.5px] text-k-ink4">{children}</p>
}
