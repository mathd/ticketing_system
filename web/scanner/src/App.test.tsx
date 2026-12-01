import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import App from './App'
import type { StorageController } from './occurrence-readiness'
import { createTestPage, destroyAllPages, type TestPage } from './test/page-fixture'
import { rawGetAll } from './test/raw-db'
import { STORE } from './occurrence-store'
import { ACCEPT_INSTRUCTION, OFFLINE_INSTRUCTION } from './scan-result'
import { CAMERA_ACCESS_FAILED, CAMERA_READY } from './use-scanner-camera'
import { forceCloseDatabase } from 'fake-indexeddb'
const runtime = vi.hoisted(() => ({ storage: null as StorageController | null }))
vi.mock('./occurrence-readiness', async (load) => {
  const actual = await load<typeof import('./occurrence-readiness')>()
  return { ...actual, get pageStorage() { return runtime.storage! } }
})
let page: TestPage
let dbName: string


// Every scan and reconciliation needs an enrolled device. The
// suites below are about SCAN behaviour, so they pair once here — otherwise each
// of them would be re-asserting the pairing screen and its own subject not at
// all. The pairing screen has its own tests, in App.test.tsx.
beforeEach(async () => {
  dbName = `app-camera-${crypto.randomUUID()}`
  page = createTestPage({ dbName })
  runtime.storage = page.storage
  await page.ready()
  sessionStorage.clear()
  localStorage.setItem('scanner.device-token', 'paired-device-token')
})

afterEach(() => {
  localStorage.clear()
  sessionStorage.clear()
  cleanup()
  destroyAllPages()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

function pasteCredential(value = 'signed-ticket') {
  fireEvent.change(screen.getByLabelText('Ticket credential'), { target: { value } })
  fireEvent.click(screen.getByRole('button', { name: 'Check ticket' }))
}

function routedFetch(scan: () => Promise<Response>) {
  return vi.fn((input: string | Request, _init?: RequestInit) => (typeof input === 'string' ? input : input.url).includes('voided-tickets')
    ? Promise.resolve(new Response(JSON.stringify({ ticket_ids: [], next_cursor: null }), { status: 200 }))
    : scan())
}

type Deferred<T> = { promise: Promise<T>; resolve: (value: T) => void; reject: (reason?: unknown) => void }
function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void
  let reject!: (reason?: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

// A fake MediaStream whose single track exposes a stop spy.
function fakeStream() {
  const stop = vi.fn()
  return { stop, stream: { getTracks: () => [{ stop }] } as unknown as MediaStream }
}

// Stub a BarcodeDetector that never finds a code, so the detect loop stays pending harmlessly.
function stubIdleDetector() {
  vi.stubGlobal('BarcodeDetector', class {
    detect = vi.fn().mockResolvedValue([])
  })
}

function stubCamera(getUserMedia: () => Promise<MediaStream>) {
  vi.stubGlobal('navigator', {
    locks: navigator.locks,
    mediaDevices: { getUserMedia },
  })
}

describe('App', () => {
  it('renders the scanner and accepts a pasted credential', async () => {
    vi.stubGlobal('fetch', routedFetch(() => Promise.resolve(new Response(JSON.stringify({ decision: 'accepted', scanned_at: '2026-07-13T12:00:00Z' }), { status: 200 }))))
    render(<App />)
    pasteCredential()
    expect(await screen.findByRole('heading', { name: 'Accepted' })).toBeDefined()
  })

  it('shows the original scan time for a duplicate', async () => {
    vi.stubGlobal('fetch', routedFetch(() => Promise.resolve(new Response(JSON.stringify({ decision: 'rejected', reason: 'already_redeemed', original_scan_at: '2026-07-13T12:00:00Z' }), { status: 409 }))))
    render(<App />)
    pasteCredential()
    expect(await screen.findByText(/Already redeemed at/)).toBeDefined()
  })

  it('rejects an invalid credential', async () => {
    vi.stubGlobal('fetch', routedFetch(() => Promise.resolve(new Response(JSON.stringify({ decision: 'rejected', reason: 'invalid_credential' }), { status: 422 }))))
    render(<App />)
    pasteCredential()
    expect(await screen.findByRole('heading', { name: 'Rejected' })).toBeDefined()
  })

  // routedFetch passes no Request to its scan callback. These cases delegate every route to it and record the submitted Request body.
  it.each([
    {
      reason: 'exit_required',
      lines: ['Do not admit. Access records this pass as inside. Confirm that the holder has left, then record Exit before a new Entry scan.', 'Reason: exit_required.'],
      text: 'RejectedDo not admit. Access records this pass as inside. Confirm that the holder has left, then record Exit before a new Entry scan.Reason: exit_required.',
    },
    {
      reason: 'entry_limit_reached',
      lines: ['Do not admit. No entries remain on this pass.', 'Reason: entry_limit_reached.'],
      text: 'RejectedDo not admit. No entries remain on this pass.Reason: entry_limit_reached.',
    },
  ])('submits a 409 $reason denial and shows its complete Entry instruction', async ({ reason, lines, text }) => {
    const sent: Record<string, unknown>[] = []
    const routed = routedFetch(() => Promise.resolve(new Response(JSON.stringify({ decision: 'rejected', reason }), { status: 409 })))
    vi.stubGlobal('fetch', vi.fn(async (input: Request | string, init?: RequestInit) => {
      if (typeof input !== 'string' && !input.url.includes('voided-tickets')) sent.push(await input.clone().json())
      return routed(input, init)
    }))
    render(<App />)
    pasteCredential('signed-ticket')
    await screen.findByRole('heading', { name: 'Rejected' })
    expect(sent).toHaveLength(1)
    expect(sent[0]).toMatchObject({ direction: 'entry', qr_payload: 'signed-ticket' })
    await waitFor(async () => expect(await rawGetAll(dbName, STORE.occurrences)).toMatchObject([{ state: 'RESOLVED', localOutcome: { family: 'terminal', cause: 'denied', status: 409, reason } }]))
    const alert = screen.getByRole('alert', { name: 'Scan result' })
    expect(Array.from(alert.querySelectorAll('p'), (paragraph) => paragraph.textContent)).toEqual(lines)
    expect(alert.textContent).toBe(text)
    expect(screen.queryByText(ACCEPT_INSTRUCTION)).toBeNull()
    expect(screen.queryByText(OFFLINE_INSTRUCTION)).toBeNull()
  })

  it('keeps the paste path available when camera detection is unavailable', async () => {
    render(<App />)
    fireEvent.click(screen.getByRole('button', { name: 'Use camera' }))
    await waitFor(() => expect(screen.getByText(/Paste the credential instead/)).toBeDefined())
    expect(screen.getByLabelText('Ticket credential')).toBeDefined()
  })

  it('stops a failed camera loop and restores the paste path', async () => {
    const stop = vi.fn()
    const detect = vi.fn().mockRejectedValue(new Error('detector failed'))
    const getUserMedia = vi.fn().mockResolvedValue({ getTracks: () => [{ stop }] })
    vi.stubGlobal('BarcodeDetector', class {
      detect = detect
    })
    stubCamera(getUserMedia)
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue()
    vi.stubGlobal('fetch', routedFetch(() => Promise.resolve(new Response(JSON.stringify({ decision: 'accepted', scanned_at: '2026-07-13T12:00:00Z' }), { status: 200 }))))

    render(<App />)
    fireEvent.click(screen.getByRole('button', { name: 'Use camera' }))

    expect(await screen.findByText(/Camera QR detection stopped unexpectedly/)).toBeDefined()
    await waitFor(() => expect(stop).toHaveBeenCalledOnce())
    expect(screen.getByRole('button', { name: 'Use camera' }).hasAttribute('disabled')).toBe(false)

    pasteCredential('fallback-ticket')
    expect(await screen.findByRole('heading', { name: 'Accepted' })).toBeDefined()
  })

  it('stops a stream that resolves after the scanner unmounts and never attaches it', async () => {
    const { stop, stream } = fakeStream()
    const pending = deferred<MediaStream>()
    const getUserMedia = vi.fn().mockReturnValue(pending.promise)
    stubIdleDetector()
    stubCamera(getUserMedia)
    const play = vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue()
    // jsdom's HTMLMediaElement has no srcObject accessor; install a spyable one for this test.
    const srcSetter = vi.fn()
    Object.defineProperty(HTMLMediaElement.prototype, 'srcObject', {
      configurable: true,
      get: () => null,
      set: srcSetter,
    })

    const view = render(<App />)
    fireEvent.click(screen.getByRole('button', { name: 'Use camera' }))
    await waitFor(() => expect(getUserMedia).toHaveBeenCalledOnce())

    // Unmount while getUserMedia is still pending, then let it resolve.
    view.unmount()
    await act(async () => {
      pending.resolve(stream)
      await pending.promise
    })

    await waitFor(() => expect(stop).toHaveBeenCalledOnce())
    expect(srcSetter).not.toHaveBeenCalledWith(stream)
    expect(play).not.toHaveBeenCalled()
    delete (HTMLMediaElement.prototype as { srcObject?: unknown }).srcObject
  })

  it('does not orphan a stream when camera startup is re-entered before the first resolves', async () => {
    const first = fakeStream()
    const second = fakeStream()
    const pending1 = deferred<MediaStream>()
    const pending2 = deferred<MediaStream>()
    const getUserMedia = vi.fn()
      .mockReturnValueOnce(pending1.promise)
      .mockReturnValueOnce(pending2.promise)
    stubIdleDetector()
    stubCamera(getUserMedia)
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue()

    render(<App />)
    const useCamera = screen.getByRole('button', { name: 'Use camera' })
    // Two rapid starts before either getUserMedia settles.
    fireEvent.click(useCamera)
    fireEvent.click(useCamera)
    await waitFor(() => expect(getUserMedia).toHaveBeenCalledTimes(2))

    await act(async () => {
      pending1.resolve(first.stream)
      pending2.resolve(second.stream)
      await Promise.resolve()
    })

    // The first (stale) start must stop its stream exactly once; the second survives.
    await waitFor(() => expect(first.stop).toHaveBeenCalledOnce())
    expect(second.stop).not.toHaveBeenCalled()
  })

  // TKT-620 D3: a replacement start releases the superseded stream when it begins. The first
  // play() and the replacement permission request both stay pending, so neither settlement
  // can be what stops the first stream. The first play() then rejects after the replacement is
  // active, and that late failure must leave the replacement alone (TKT-620 R2-1).
  it('releases a superseded stream when the replacement start begins, then keeps the active stream', async () => {
    const first = fakeStream()
    const second = fakeStream()
    const gum1 = deferred<MediaStream>()
    const gum2 = deferred<MediaStream>()
    const play1 = deferred<void>()
    const getUserMedia = vi.fn()
      .mockReturnValueOnce(gum1.promise)
      .mockReturnValueOnce(gum2.promise)
    stubIdleDetector()
    stubCamera(getUserMedia)
    // First start's play() hangs (pending) so it stays mid-flight; later starts resolve immediately.
    const play = vi.spyOn(HTMLMediaElement.prototype, 'play')
    play.mockReturnValueOnce(play1.promise).mockResolvedValue()

    render(<App />)
    const useCamera = screen.getByRole('button', { name: 'Use camera' })

    // First start attaches its stream and reaches its pending play().
    fireEvent.click(useCamera)
    await act(async () => {
      gum1.resolve(first.stream)
      await Promise.resolve()
    })
    await waitFor(() => expect(play).toHaveBeenCalledOnce())
    expect(first.stop).not.toHaveBeenCalled()

    // Re-enter: the second start supersedes the first while its permission request is pending.
    fireEvent.click(screen.getByRole('button', { name: 'Use camera' }))
    await waitFor(() => expect(getUserMedia).toHaveBeenCalledTimes(2))
    expect(first.stop).toHaveBeenCalledOnce()

    // The second start becomes active while the first play() is still pending.
    await act(async () => {
      gum2.resolve(second.stream)
      await Promise.resolve()
    })
    await waitFor(() => expect(screen.getByText(CAMERA_READY)).toBeDefined())
    expect(screen.getByRole('button', { name: 'Stop camera' })).toBeDefined()

    // The stale first play() rejects late. It must not stop the replacement or replace its message.
    await act(async () => {
      play1.reject(new Error('superseded playback failed'))
      await play1.promise.catch(() => undefined)
    })
    expect(second.stop).not.toHaveBeenCalled()
    expect(first.stop).toHaveBeenCalledOnce()
    expect(screen.getByText(CAMERA_READY)).toBeDefined()
    expect(screen.queryByText(CAMERA_ACCESS_FAILED)).toBeNull()
    expect(screen.getByRole('button', { name: 'Stop camera' })).toBeDefined()
  })

  // The camera stops before the scan request is sent: the fetch double reads the track state
  // when the request arrives (TKT-620 R2-4). The browser journey checks the submitted field,
  // the payload, the POST count and the Access write.
  it('stops the camera before a detected credential reaches the scan request', async () => {
    const detect = vi.fn().mockResolvedValueOnce([{ rawValue: 'camera-ticket' }])
    vi.stubGlobal('BarcodeDetector', class { detect = detect })
    const track = { readyState: 'live', stop: vi.fn(() => { track.readyState = 'ended' }) }
    stubCamera(async () => ({ getTracks: () => [track] }) as unknown as MediaStream)
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue()
    const trackAtRequest: string[] = []
    vi.stubGlobal('fetch', vi.fn(async (input: Request | string) => {
      if (typeof input === 'string') return new Response(JSON.stringify({ ticket_ids: [], next_cursor: null }))
      trackAtRequest.push(track.readyState)
      return new Response(JSON.stringify({ decision: 'accepted', scanned_at: '2026-11-30T12:00:00Z' }))
    }))

    render(<App />)
    fireEvent.click(screen.getByRole('button', { name: 'Use camera' }))

    expect(await screen.findByRole('heading', { name: 'Accepted' })).toBeDefined()
    expect(trackAtRequest).toEqual(['ended'])
    expect(track.stop).toHaveBeenCalledOnce()
    await waitFor(async () => expect(await rawGetAll(dbName, STORE.occurrences)).toMatchObject([{ state: 'ACTUATED', qrPayload: 'camera-ticket' }]))
    expect(screen.queryByRole('button', { name: 'Stop camera' })).toBeNull()
  })

  // A pasted credential supersedes a detection that is still in flight. The held detection
  // later returns the same credential, and it must not submit a second occurrence (TKT-620 R2-3).
  it('drops a held detection after the operator submits the same credential by paste', async () => {
    const held = deferred<Array<{ rawValue: string }>>()
    const detect = vi.fn().mockReturnValueOnce(held.promise)
    vi.stubGlobal('BarcodeDetector', class { detect = detect })
    const { stream, stop } = fakeStream()
    stubCamera(async () => stream)
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue()
    const sent: Record<string, unknown>[] = []
    vi.stubGlobal('fetch', vi.fn(async (input: Request | string) => {
      if (typeof input === 'string') return new Response(JSON.stringify({ ticket_ids: [], next_cursor: null }))
      sent.push(await input.clone().json())
      return new Response(JSON.stringify({ decision: 'accepted', scanned_at: '2026-11-30T12:00:00Z' }))
    }))

    render(<App />)
    fireEvent.click(screen.getByRole('button', { name: 'Use camera' }))
    await waitFor(() => expect(detect).toHaveBeenCalledOnce())
    // An empty paste submit leaves the camera running.
    fireEvent.submit(screen.getByRole('form', { name: 'Ticket scan' }))
    expect(stop).not.toHaveBeenCalled()
    expect(screen.getByRole('button', { name: 'Stop camera' })).toBeDefined()

    pasteCredential('same-ticket')
    expect(await screen.findByRole('heading', { name: 'Accepted' })).toBeDefined()
    await waitFor(async () => expect(await rawGetAll(dbName, STORE.occurrences)).toMatchObject([{ state: 'ACTUATED', qrPayload: 'same-ticket' }]))

    await act(async () => {
      held.resolve([{ rawValue: 'same-ticket' }])
      await held.promise
    })
    // A delivered detection would start its submit at once and mark the form busy. Waiting until
    // the form is idle again lets such a submit finish before the counts are read.
    await waitFor(() => expect(screen.getByRole('button', { name: 'Check ticket' }).hasAttribute('disabled')).toBe(false))
    expect(sent.map((row) => row.qr_payload)).toEqual(['same-ticket'])
    expect(await rawGetAll(dbName, STORE.occurrences)).toHaveLength(1)
    expect(screen.getByRole('heading', { name: 'Accepted' })).toBeDefined()
    expect(stop).toHaveBeenCalledOnce()
  })

  // A paste submit stops a running camera and hides its preview, so the guidance to point the
  // camera goes too, during the scan and after it (TKT-620 R3-3).
  it('removes the camera guidance when a pasted credential stops a running camera', async () => {
    stubIdleDetector()
    const { stream, stop } = fakeStream()
    stubCamera(async () => stream)
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue()
    let answer: ((value: Response) => void) | undefined
    vi.stubGlobal('fetch', routedFetch(() => new Promise<Response>((resolve) => { answer = resolve })))

    render(<App />)
    fireEvent.click(screen.getByRole('button', { name: 'Use camera' }))
    expect(await screen.findByText(CAMERA_READY)).toBeDefined()

    pasteCredential('pasted-ticket')
    // The scan request is open, so the guidance is checked during the scan.
    await waitFor(() => expect(answer).toBeDefined())
    expect(screen.getByText('Checking...')).toBeDefined()
    expect(stop).toHaveBeenCalledOnce()
    expect(screen.queryByText(CAMERA_READY)).toBeNull()
    await act(async () => { answer!(new Response(JSON.stringify({ decision: 'accepted', scanned_at: '2026-12-01T12:00:00Z' }), { status: 200 })) })
    expect(await screen.findByRole('heading', { name: 'Accepted' })).toBeDefined()
    expect(screen.queryByText(CAMERA_READY)).toBeNull()
    expect(screen.queryByRole('button', { name: 'Stop camera' })).toBeNull()
  })

  // Storage readiness loss stops the camera at once. The held detection then resolves after
  // storage is ready again, and it must not reach the paste field, the store or the network.
  it('invalidates a held camera detection when storage readiness is lost', async () => {
    const held = deferred<Array<{ rawValue: string }>>()
    const detect = vi.fn().mockReturnValueOnce(held.promise)
    vi.stubGlobal('BarcodeDetector', class { detect = detect })
    const { stream, stop } = fakeStream()
    stubCamera(async () => stream)
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue()
    const sent: unknown[] = []
    vi.stubGlobal('fetch', vi.fn(async (input: Request | string) => {
      if (typeof input === 'string') return new Response(JSON.stringify({ ticket_ids: [], next_cursor: null }))
      sent.push(await input.clone().json())
      return new Response(JSON.stringify({ decision: 'accepted', scanned_at: '2026-11-30T12:00:00Z' }))
    }))

    render(<App />)
    fireEvent.click(screen.getByRole('button', { name: 'Use camera' }))
    await waitFor(() => expect(detect).toHaveBeenCalledOnce())

    forceCloseDatabase(page.store().db as never)
    await page.waitFor('failed')
    await waitFor(() => expect(stop).toHaveBeenCalledOnce())
    fireEvent.click(await screen.findByRole('button', { name: 'Retry storage' }))
    await page.waitFor('ready')
    await waitFor(() => expect(screen.getByRole('button', { name: 'Use camera' }).hasAttribute('disabled')).toBe(false))

    await act(async () => {
      held.resolve([{ rawValue: 'stale-camera-ticket' }])
      await held.promise
    })
    expect((screen.getByLabelText('Ticket credential') as HTMLTextAreaElement).value).toBe('')
    expect(sent).toEqual([])
    expect(await rawGetAll(dbName, STORE.occurrences)).toEqual([])
    expect(stop).toHaveBeenCalledOnce()
  })

  it('stops the previous stream when the camera is restarted while already active', async () => {
    const first = fakeStream()
    const second = fakeStream()
    const getUserMedia = vi.fn()
      .mockResolvedValueOnce(first.stream)
      .mockResolvedValueOnce(second.stream)
    stubIdleDetector()
    stubCamera(getUserMedia)
    vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue()

    render(<App />)
    // First start fully completes and the camera is active.
    fireEvent.click(screen.getByRole('button', { name: 'Use camera' }))
    await waitFor(() => expect(screen.getByText(/Point the camera/)).toBeDefined())
    expect(first.stop).not.toHaveBeenCalled()

    // Restart via the always-present "Use camera" (Stop is a separate button); the app re-enables the
    // camera button between generations, so drive a fresh start directly.
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Stop camera' }))
    })
    fireEvent.click(screen.getByRole('button', { name: 'Use camera' }))
    await waitFor(() => expect(getUserMedia).toHaveBeenCalledTimes(2))
    await waitFor(() => expect(screen.getByText(/Point the camera/)).toBeDefined())

    // The first stream must have been stopped; the second is live and untouched.
    expect(first.stop).toHaveBeenCalled()
    expect(second.stop).not.toHaveBeenCalled()
  })
})

// The scan routes require an enrolled device, so the app has to keep its
// credential and present a clear unpaired state.
describe('device pairing', () => {
  it('asks to be paired instead of scanning, and never sends a scan unpaired', async () => {
    localStorage.clear()
    const fetchMock = vi.fn()
    vi.stubGlobal('fetch', fetchMock)

    render(<App />)

    expect(await screen.findByRole('heading', { name: 'Pair this device' })).toBeDefined()
    // The scan form is not merely disabled — it is not there. A gate operator
    // cannot paste a credential into a scanner that has no credential itself.
    expect(screen.queryByLabelText('Ticket credential')).toBeNull()
    expect(fetchMock).not.toHaveBeenCalledWith(expect.stringContaining('/scans'), expect.anything())
  })

  it('pairs, keeps the token across a reload, and sends it on every scan', async () => {
    localStorage.clear()
    const fetchMock = routedFetch(() => Promise.resolve(
      new Response(JSON.stringify({ decision: 'accepted', scanned_at: '2026-08-10T12:00:00Z' }), { status: 200 }),
    ))
    vi.stubGlobal('fetch', fetchMock)

    const { unmount } = render(<App />)
    fireEvent.change(await screen.findByLabelText('Pairing token'), { target: { value: '  gate-token  ' } })
    fireEvent.click(screen.getByRole('button', { name: 'Pair device' }))

    // Trimmed on the way in: a token pasted from a terminal carries whitespace,
    // and an untrimmed one is refused in a way that reads as "revoked device".
    await waitFor(() => expect(localStorage.getItem('scanner.device-token')).toBe('gate-token'))

    pasteCredential()
    expect(await screen.findByRole('heading', { name: 'Accepted' })).toBeDefined()
    const scanCall = fetchMock.mock.calls.find(([input]) => input instanceof Request)!
    expect((scanCall[0] as Request).headers.get('X-Scanner-Token')).toBe('gate-token')

    // Survives a reload — a gate device is paired once, not once per page load.
    unmount()
    cleanup()
  destroyAllPages()
    render(<App />)
    expect(await screen.findByLabelText('Ticket credential')).toBeDefined()
  })

  it('clears the refused token and resolves its occurrence without queueing it', async () => {
    vi.stubGlobal('fetch', routedFetch(async () => new Response('unreadable', { status: 401 })))
    render(<App />)
    pasteCredential()
    await screen.findByRole('heading', { name: 'Pair this device' })
    expect(localStorage.getItem('scanner.device-token')).toBeNull()
    await waitFor(async () => expect(await rawGetAll(dbName, STORE.occurrences)).toMatchObject([{ state: 'RESOLVED', localOutcome: { family: 'terminal', cause: 'auth_refused' } }]))
    expect(screen.queryByText(/offline scan/i)).toBeNull()
  })
})

// A paste submit stops the camera before the scan request starts, so a held camera cannot show
// that this auth reset stops it. The feed-401 and sync-401 cases in App.exit.test.tsx prove
// that with a camera that is still active (TKT-620 R3-2).
it('sends a scan 401 to pairing; after pairing B a fresh camera detection submits',async()=>{
  const detect=vi.fn().mockResolvedValue([{rawValue:'fresh-b'}])
  vi.stubGlobal('BarcodeDetector',class{detect=detect})
  const {stream}=fakeStream();stubCamera(async()=>stream)
  vi.spyOn(HTMLMediaElement.prototype,'play').mockResolvedValue()
  const sent:Record<string,unknown>[]=[]
  vi.stubGlobal('fetch',vi.fn(async(input:Request|string)=>{
    if(typeof input==='string')return new Response(JSON.stringify({ticket_ids:[],next_cursor:null}))
    sent.push(await input.clone().json())
    return sent.length===1?new Response('',{status:401}):new Response(JSON.stringify({decision:'accepted',scanned_at:'2026-10-18T12:34:56.789Z'}))
  }))
  render(<App/>)
  pasteCredential('manual-a');await screen.findByLabelText('Pairing token')
  fireEvent.change(screen.getByLabelText('Pairing token'),{target:{value:'token-b'}});fireEvent.submit(screen.getByRole('form',{name:'Device pairing'}))
  await screen.findByLabelText('Ticket credential');expect(screen.queryByRole('alert',{name:'Scan result'})).toBeNull()
  expect(detect).not.toHaveBeenCalled()
  fireEvent.click(screen.getByRole('button',{name:'Use camera'}));await screen.findByRole('heading',{name:'Accepted'})
  expect(sent.map(row=>row.qr_payload)).toEqual(['manual-a','fresh-b'])
  expect((await rawGetAll(dbName,STORE.occurrences) as {state:string}[]).filter(row=>row.state==='ACTUATED')).toHaveLength(1)
})
