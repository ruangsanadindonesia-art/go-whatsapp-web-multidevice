import { ExternalLink } from 'lucide-react'
import { PageHeading } from '../components/ornament'
import { t } from '../i18n/id'
import { apiRoot } from '../lib/api'

/**
 * Shows a server-rendered admin page (CS AI settings, integrations) inside the
 * panel layout. Both pages allow same-origin framing only.
 */
export function EmbeddedPage({ page, path }: { page: 'csAI' | 'integrations'; path: string }) {
  const copy = t.embedded[page]
  const src = apiRoot() + path
  return (
    <>
      <div className="flex items-start justify-between gap-3">
        <PageHeading eyebrow={copy.eyebrow} title={copy.title} accent={copy.accent} />
        <a
          href={src}
          target="_blank"
          rel="noopener"
          className="mt-1 inline-flex shrink-0 items-center gap-1.5 text-[13px] font-medium text-teal-600 underline decoration-gold-500 underline-offset-4 hover:text-teal-900"
        >
          <ExternalLink size={14} aria-hidden /> {t.embedded.openFull}
        </a>
      </div>
      <iframe
        key={src}
        src={src}
        title={`${t.embedded.frameTitle}: ${copy.title}`}
        className="block h-[calc(100dvh-15rem)] min-h-[480px] w-full rounded-lg border border-sage-300 bg-white md:h-[calc(100dvh-13rem)]"
      />
    </>
  )
}
