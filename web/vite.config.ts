import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

export default defineConfig({
  plugins: [react()],
  server: {
    proxy: {
      '/api': 'http://localhost:8765',
      '/vault-assets': 'http://localhost:8765',
    },
  },
  build: {
    outDir: '../agents/static',
    emptyOutDir: true,
  },
})
