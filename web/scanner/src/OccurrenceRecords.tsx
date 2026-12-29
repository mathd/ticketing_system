import { useEffect, useState } from 'react'
import type { StorageController } from './occurrence-readiness'
import type { NoticeView } from './occurrence-store'
import { STORAGE_UNAVAILABLE } from './scan-result'

/** All pages show the durable recovery notices, independent of their pairing state. */
export function OccurrenceRecords({ storage, refresh }: { storage: StorageController; refresh: number }) {
  const [notices, setNotices] = useState<NoticeView[]>([])
  const [readFailed, setReadFailed] = useState(false)
  const [noticeFailures, setNoticeFailures] = useState<Set<string>>(new Set())
  const [revision, setRevision] = useState(0)
  const [state, setState] = useState(storage.state)
  useEffect(() => storage.subscribe(setState), [storage])
  useEffect(() => {
    let active = true
    void storage.readyStore()?.readNotices().then((next) => {
      if (!active) return
      setReadFailed(false)
      setNotices(next)
    }).catch(() => { if (active) setReadFailed(true) })
    return () => { active = false }
  }, [storage, state, refresh, revision])
  const ready = state.status === 'ready'
  const acknowledgeNotice = async (id: string) => {
    try {
      const store = storage.readyStore()
      if (!store) throw new Error('storage unavailable')
      await store.acknowledgeNotice(id)
      setNoticeFailures((previous) => { const next = new Set(previous); next.delete(id); return next })
      setRevision((value) => value + 1)
    } catch {
      setNoticeFailures((previous) => new Set(previous).add(id))
    }
  }
  return <section aria-label="Local scanner records" className="local-records">
    {readFailed && ready && <p role="alert">{STORAGE_UNAVAILABLE}</p>}
    {notices.map((notice) => <section key={notice.occurrenceId} aria-label={`Recovered scan ${notice.occurrenceId}`}>
      <h2>Recovered scan</h2>
      <p>Scan {notice.occurrenceId} at {notice.occurredAt ?? 'unknown'}. Type: {notice.type === 'normal' ? notice.direction : notice.type ?? 'unknown'}. Recovery cause: uncertain_recovery. Sync state: {notice.syncState}.</p>
      <p>The prior result and physical passage are unknown. Do not admit from this notice.</p>
      <form onSubmit={(event) => { event.preventDefault(); void acknowledgeNotice(notice.occurrenceId) }}>
        <button type="submit" disabled={!ready}>Acknowledge recovery notice</button>
      </form>
      {noticeFailures.has(notice.occurrenceId) && <p role="alert">Notice acknowledgement failed. The notice remains.</p>}
    </section>)}
  </section>
}
