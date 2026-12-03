import { StrictMode, startTransition, useEffect, useLayoutEffect, useState } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from 'vitest'
import { act, cleanup, render, screen } from '@testing-library/react'
import {
  CAMERA_ACCESS_FAILED, CAMERA_DETECTION_STOPPED, CAMERA_PREVIEW_UNAVAILABLE, CAMERA_READY, CAMERA_UNAVAILABLE,
  useScannerCamera, type ScannerCamera,
} from './use-scanner-camera'

// The hook contract (TKT-620). The App suites prove the scanner wiring. These tests pin the
// camera resources directly: every owned track, the owned preview source, the frame handle,
// and the number of delivered values.

type Codes = Array<{ rawValue?: string }>
type Deferred<T> = { promise: Promise<T>; resolve: (value: T) => void; reject: (reason?: unknown) => void }
function deferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void
  let reject!: (reason?: unknown) => void
  const promise = new Promise<T>((res, rej) => { resolve = res; reject = rej })
  return { promise, resolve, reject }
}

// Two tracks with separate stop spies, so a release that stops only the first track fails.
function twoTrackStream() {
  const stops = [vi.fn(), vi.fn()]
  const stream = { getTracks: () => stops.map((stop) => ({ stop })) } as unknown as MediaStream
  return { stream, stops }
}
const expectStoppedOnce = (stops: Mock[]) => stops.forEach((stop) => expect(stop).toHaveBeenCalledOnce())
const expectNotStopped = (stops: Mock[]) => stops.forEach((stop) => expect(stop).not.toHaveBeenCalled())

// A controlled frame queue. A canceled handle leaves the queue, so it can never run.
let frames: Map<number, FrameRequestCallback>
let nextFrame: number
let requestFrame: Mock<(callback: FrameRequestCallback) => number>
let cancelFrame: Mock<(id: number) => void>
async function runFrame(id: number) {
  const callback = frames.get(id)
  if (!callback) throw new Error(`frame ${id} is not pending`)
  frames.delete(id)
  await act(async () => { callback(0); await flush() })
}
const lastFrame = () => requestFrame.mock.results.at(-1)?.value as number

// jsdom has no srcObject accessor. This one stores the value and records every assignment.
let srcSetter: Mock<(value: MediaProvider | null) => void>
let play: ReturnType<typeof vi.spyOn>

let camera: ScannerCamera
function Harness({ withVideo = true }: { withVideo?: boolean }) {
  const hook = useScannerCamera()
  const { videoRef, cameraActive, cameraMessage } = hook
  // Published after each commit, so the tests act on the latest render.
  useLayoutEffect(() => { camera = hook })
  return <>
    {withVideo && <video ref={videoRef} aria-label="Camera preview" />}
    <p data-testid="active">{cameraActive ? 'active' : 'idle'}</p>
    <p data-testid="message">{cameraMessage}</p>
  </>
}
const active = () => screen.getByTestId('active').textContent
const message = () => screen.getByTestId('message').textContent

async function flush() {
  for (let i = 0; i < 10; i += 1) await Promise.resolve()
}
async function startCamera(onDetected: (value: string) => void = vi.fn()) {
  await act(async () => { void camera.start(onDetected); await flush() })
}

function stubDetector(detect: (source: HTMLVideoElement) => Promise<Codes>) {
  const constructed = vi.fn()
  vi.stubGlobal('BarcodeDetector', class {
    constructor() { constructed() }
    detect = detect
  })
  return constructed
}
function stubMedia(getUserMedia: () => Promise<MediaStream>) {
  vi.stubGlobal('navigator', { mediaDevices: { getUserMedia } })
}

beforeEach(() => {
  frames = new Map()
  nextFrame = 100
  requestFrame = vi.fn((callback: FrameRequestCallback) => { nextFrame += 1; frames.set(nextFrame, callback); return nextFrame })
  cancelFrame = vi.fn((id: number) => { frames.delete(id) })
  vi.stubGlobal('requestAnimationFrame', requestFrame)
  vi.stubGlobal('cancelAnimationFrame', cancelFrame)
  const sources = new WeakMap<HTMLMediaElement, MediaProvider | null>()
  srcSetter = vi.fn()
  Object.defineProperty(HTMLMediaElement.prototype, 'srcObject', {
    configurable: true,
    get(this: HTMLMediaElement) { return sources.get(this) ?? null },
    set(this: HTMLMediaElement, value: MediaProvider | null) { srcSetter(value); sources.set(this, value) },
  })
  play = vi.spyOn(HTMLMediaElement.prototype, 'play').mockResolvedValue()
})

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  delete (HTMLMediaElement.prototype as { srcObject?: unknown }).srcObject
})

describe('useScannerCamera', () => {
  it('keeps stop stable across renders and camera state changes', async () => {
    stubDetector(vi.fn().mockResolvedValue([]))
    stubMedia(vi.fn().mockResolvedValue(twoTrackStream().stream))
    const view = render(<Harness />)
    const stop = camera.stop
    view.rerender(<Harness />)
    expect(camera.stop).toBe(stop)
    await startCamera()
    expect(active()).toBe('active')
    expect(camera.stop).toBe(stop)
  })

  it('reports a missing detector before it asks for the camera', async () => {
    const getUserMedia = vi.fn().mockResolvedValue(twoTrackStream().stream)
    stubMedia(getUserMedia)
    render(<Harness />)
    await startCamera()
    expect(message()).toBe(CAMERA_UNAVAILABLE)
    expect(getUserMedia).not.toHaveBeenCalled()
  })

  it('reports missing media devices before it builds a detector', async () => {
    const constructed = stubDetector(vi.fn().mockResolvedValue([]))
    vi.stubGlobal('navigator', {})
    render(<Harness />)
    await startCamera()
    expect(message()).toBe(CAMERA_UNAVAILABLE)
    expect(constructed).not.toHaveBeenCalled()
    expect(active()).toBe('idle')
  })

  it('releases the attached stream and its frame when a replacement start begins', async () => {
    const detect = vi.fn().mockResolvedValue([])
    stubDetector(detect)
    const first = twoTrackStream()
    const second = twoTrackStream()
    const replacement = deferred<MediaStream>()
    stubMedia(vi.fn().mockResolvedValueOnce(first.stream).mockReturnValueOnce(replacement.promise))
    render(<Harness />)
    await startCamera()
    expect(active()).toBe('active')
    expect(srcSetter).toHaveBeenLastCalledWith(first.stream)
    const pending = lastFrame()
    expect(frames.has(pending)).toBe(true)

    // The replacement permission request stays pending.
    await startCamera()
    expectStoppedOnce(first.stops)
    expect(cancelFrame).toHaveBeenCalledWith(pending)
    expect(frames.has(pending)).toBe(false)
    expect(srcSetter).toHaveBeenLastCalledWith(null)
    expect(active()).toBe('idle')
    expect(detect).toHaveBeenCalledOnce()

    await act(async () => { replacement.resolve(second.stream); await flush() })
    expect(active()).toBe('active')
    expect(srcSetter).toHaveBeenLastCalledWith(second.stream)
    expectNotStopped(second.stops)
  })

  it('stop cancels the pending frame, stops every track and detaches the preview', async () => {
    const detect = vi.fn().mockResolvedValue([])
    stubDetector(detect)
    const { stream, stops } = twoTrackStream()
    stubMedia(vi.fn().mockResolvedValue(stream))
    render(<Harness />)
    await startCamera()
    const pending = lastFrame()
    const callback = frames.get(pending)!

    act(() => camera.stop())
    expect(cancelFrame).toHaveBeenCalledWith(pending)
    expect(frames.has(pending)).toBe(false)
    expectStoppedOnce(stops)
    expect(srcSetter).toHaveBeenLastCalledWith(null)
    expect(active()).toBe('idle')

    // Even a frame that escaped cancellation reads nothing from the preview.
    await act(async () => { callback(0); await flush() })
    expect(detect).toHaveBeenCalledOnce()
  })

  it.each(['resolve', 'reject'] as const)('drops a detection that settles (%s) after stop', async (settle) => {
    const held = deferred<Codes>()
    stubDetector(vi.fn().mockReturnValueOnce(held.promise))
    const { stream, stops } = twoTrackStream()
    stubMedia(vi.fn().mockResolvedValue(stream))
    const onDetected = vi.fn()
    render(<Harness />)
    await startCamera(onDetected)
    act(() => camera.stop())
    expectStoppedOnce(stops)
    const requested = requestFrame.mock.calls.length

    await act(async () => {
      if (settle === 'resolve') held.resolve([{ rawValue: 'late-ticket' }])
      else held.reject(new Error('late detector failure'))
      await flush()
    })
    expect(onDetected).not.toHaveBeenCalled()
    expect(requestFrame.mock.calls.length).toBe(requested)
    // Stop removed the ready guidance, and a late failure shows no fallback (TKT-620 R3-3).
    expect(message()).toBe('')
    expect(active()).toBe('idle')
  })

  it('releases an active camera with a pending frame on unmount', async () => {
    stubDetector(vi.fn().mockResolvedValue([]))
    const { stream, stops } = twoTrackStream()
    stubMedia(vi.fn().mockResolvedValue(stream))
    const view = render(<Harness />)
    await startCamera()
    const pending = lastFrame()
    view.unmount()
    expect(cancelFrame).toHaveBeenCalledWith(pending)
    expectStoppedOnce(stops)
    expect(srcSetter).toHaveBeenLastCalledWith(null)
  })

  it('drops a detection that resolves after unmount', async () => {
    const held = deferred<Codes>()
    stubDetector(vi.fn().mockReturnValueOnce(held.promise))
    const { stream, stops } = twoTrackStream()
    stubMedia(vi.fn().mockResolvedValue(stream))
    const onDetected = vi.fn()
    const view = render(<Harness />)
    await startCamera(onDetected)
    view.unmount()
    expectStoppedOnce(stops)
    await act(async () => { held.resolve([{ rawValue: 'late-ticket' }]); await flush() })
    expect(onDetected).not.toHaveBeenCalled()
    expect(frames.size).toBe(0)
  })

  // The window between the commit that removes the consumer and React's passive cleanup
  // (TKT-620 R1-1). Inside act, React flushes passive effects in the same synchronous pass as
  // the commit, so this case removes the consumer in a transition outside act. React then runs
  // passive cleanup in a later scheduler task, and the detection settles in the gap.
  it('drops a detection that settles after the removal commit and before passive cleanup', async () => {
    const held = deferred<Codes>()
    stubDetector(vi.fn().mockReturnValueOnce(held.promise))
    const { stream, stops } = twoTrackStream()
    stubMedia(vi.fn().mockResolvedValue(stream))
    const onDetected = vi.fn()
    const passiveCleanup = deferred<void>()
    let passiveCleanupRan = false
    const settled: Array<{ passiveCleanupRan: boolean; delivered: number; tracksStopped: boolean }> = []
    // Removed with the hook. Its passive cleanup runs in the same flush as the hook's own.
    function PassiveMarker() {
      useEffect(() => () => { passiveCleanupRan = true; passiveCleanup.resolve() }, [])
      return null
    }
    // Stays mounted. Its layout effect runs in the removal commit, after every layout cleanup
    // of the removed tree, and settles the held detection there.
    function Settle({ shown }: { shown: boolean }) {
      useLayoutEffect(() => {
        if (shown) return
        held.resolve([{ rawValue: 'late-ticket' }])
        // Registered after the hook's await, so this runs after the hook's continuation.
        void held.promise.then(() => {
          settled.push({ passiveCleanupRan, delivered: onDetected.mock.calls.length, tracksStopped: stops.every((stop) => stop.mock.calls.length === 1) })
        })
      }, [shown])
      return null
    }
    let hide!: () => void
    function Parent() {
      const [shown, setShown] = useState(true)
      useLayoutEffect(() => { hide = () => setShown(false) }, [])
      return <>{shown && <><Harness /><PassiveMarker /></>}<Settle shown={shown} /></>
    }
    render(<Parent />)
    await startCamera(onDetected)
    expect(active()).toBe('active')

    const actEnvironment = globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }
    const previous = actEnvironment.IS_REACT_ACT_ENVIRONMENT
    actEnvironment.IS_REACT_ACT_ENVIRONMENT = false
    try {
      startTransition(hide)
      await passiveCleanup.promise
    } finally {
      actEnvironment.IS_REACT_ACT_ENVIRONMENT = previous
    }
    // The detection settled inside the window, and the camera was already invalidated there.
    expect(settled).toEqual([{ passiveCleanupRan: false, delivered: 0, tracksStopped: true }])
    expect(onDetected).not.toHaveBeenCalled()
    expectStoppedOnce(stops)
    expect(frames.size).toBe(0)
  })

  // Frame selection (TKT-633). A result is eligible when its rawValue has non-whitespace text.
  // The first eligible result in detector order is delivered unchanged, once. A frame without one
  // delivers nothing and schedules the next frame.
  it('delivers the first of two eligible values, unchanged, once', async () => {
    const detect = vi.fn().mockResolvedValueOnce([{ rawValue: '  FIRST  ' }, { rawValue: 'SECOND' }]).mockResolvedValue([])
    stubDetector(detect)
    stubMedia(vi.fn().mockResolvedValue(twoTrackStream().stream))
    const onDetected = vi.fn()
    render(<Harness />)
    await startCamera(onDetected)
    expect(detect).toHaveBeenCalledOnce()
    expect(onDetected).toHaveBeenCalledOnce()
    expect(onDetected).toHaveBeenCalledWith('  FIRST  ')
    expect(requestFrame).not.toHaveBeenCalled()
    expect(frames.size).toBe(0)
  })

  // One row per rejected input class, each followed by a usable value in the same frame.
  it.each([
    ['an empty first value', [{ rawValue: '' }, { rawValue: 'VALID' }]],
    ['a whitespace-only first value', [{ rawValue: '  ' }, { rawValue: 'VALID' }]],
    ['a first result without rawValue', [{}, { rawValue: 'VALID' }]],
  ] as Array<[string, Codes]>)('delivers the later usable value once after %s in the same frame', async (_, codes) => {
    const detect = vi.fn().mockResolvedValueOnce(codes).mockResolvedValue([])
    stubDetector(detect)
    stubMedia(vi.fn().mockResolvedValue(twoTrackStream().stream))
    const onDetected = vi.fn()
    render(<Harness />)
    await startCamera(onDetected)
    expect(detect).toHaveBeenCalledOnce()
    expect(onDetected).toHaveBeenCalledOnce()
    expect(onDetected).toHaveBeenCalledWith('VALID')
    expect(requestFrame).not.toHaveBeenCalled()
    expect(frames.size).toBe(0)
  })

  it('delivers nothing and schedules one frame after each result without a usable value', async () => {
    // The whitespace value comes first: a truthiness check alone would deliver it.
    const detect = vi.fn()
      .mockResolvedValueOnce([])
      .mockResolvedValueOnce([{ rawValue: ' \t\n ' }, { rawValue: '' }, {}])
      .mockResolvedValue([])
    stubDetector(detect)
    const { stream, stops } = twoTrackStream()
    stubMedia(vi.fn().mockResolvedValue(stream))
    const onDetected = vi.fn()
    render(<Harness />)
    await startCamera(onDetected)
    expect(detect).toHaveBeenCalledOnce()
    expect(onDetected).not.toHaveBeenCalled()
    expect(active()).toBe('active')
    expect(requestFrame).toHaveBeenCalledOnce()
    expect(frames.size).toBe(1)

    await runFrame(lastFrame())
    expect(detect).toHaveBeenCalledTimes(2)
    expect(onDetected).not.toHaveBeenCalled()
    expect(active()).toBe('active')
    expectNotStopped(stops)
    expect(requestFrame).toHaveBeenCalledTimes(2)
    expect(frames.size).toBe(1)
  })

  it('stops every track of a permission result that arrives after stop and never attaches it', async () => {
    stubDetector(vi.fn().mockResolvedValue([]))
    const late = deferred<MediaStream>()
    stubMedia(vi.fn().mockReturnValue(late.promise))
    const { stream, stops } = twoTrackStream()
    render(<Harness />)
    await startCamera()
    act(() => camera.stop())
    await act(async () => { late.resolve(stream); await flush() })
    expectStoppedOnce(stops)
    expect(srcSetter).not.toHaveBeenCalled()
    expect(play).not.toHaveBeenCalled()
    expect(active()).toBe('idle')
  })

  it('keeps the newer preview and its message when a superseded permission request is rejected', async () => {
    stubDetector(vi.fn().mockResolvedValue([]))
    const rejecting = deferred<MediaStream>()
    const current = twoTrackStream()
    stubMedia(vi.fn().mockReturnValueOnce(rejecting.promise).mockResolvedValueOnce(current.stream))
    render(<Harness />)
    await startCamera()
    await startCamera()
    expect(active()).toBe('active')
    await act(async () => { rejecting.reject(new Error('denied late')); await flush() })
    expect(message()).toBe(CAMERA_READY)
    expect(active()).toBe('active')
    expectNotStopped(current.stops)
  })

  it('does not activate a superseded start whose playback resumes late, or build its detector', async () => {
    const detect = vi.fn().mockResolvedValue([])
    const constructed = stubDetector(detect)
    const first = twoTrackStream()
    const replacement = deferred<MediaStream>()
    stubMedia(vi.fn().mockResolvedValueOnce(first.stream).mockReturnValueOnce(replacement.promise))
    const firstPlay = deferred<void>()
    play.mockReturnValueOnce(firstPlay.promise)
    render(<Harness />)
    await startCamera()
    await startCamera()
    expectStoppedOnce(first.stops)
    // The replacement permission request is still pending.
    await act(async () => { firstPlay.resolve(); await flush() })
    expect(active()).toBe('idle')
    expect(message()).toBe('')
    expect(constructed).not.toHaveBeenCalled()
    expect(detect).not.toHaveBeenCalled()
    expect(frames.size).toBe(0)
  })

  it('stops the tracks and reports when there is no preview to attach to', async () => {
    stubDetector(vi.fn().mockResolvedValue([]))
    const { stream, stops } = twoTrackStream()
    stubMedia(vi.fn().mockResolvedValue(stream))
    render(<Harness withVideo={false} />)
    await startCamera()
    expectStoppedOnce(stops)
    expect(message()).toBe(CAMERA_PREVIEW_UNAVAILABLE)
    expect(play).not.toHaveBeenCalled()
    expect(active()).toBe('idle')
  })

  // A current rejection owns no stream: the camera stays idle, nothing attaches, and the
  // operator is told to paste the credential (TKT-620 A2-2).
  it('reports a rejected camera permission and attaches nothing', async () => {
    const constructed = stubDetector(vi.fn().mockResolvedValue([]))
    const getUserMedia = vi.fn().mockRejectedValue(new Error('denied'))
    stubMedia(getUserMedia)
    render(<Harness />)
    await startCamera()
    expect(getUserMedia).toHaveBeenCalledOnce()
    expect(active()).toBe('idle')
    expect(srcSetter).not.toHaveBeenCalled()
    expect(play).not.toHaveBeenCalled()
    expect(constructed).not.toHaveBeenCalled()
    expect(message()).toBe(CAMERA_ACCESS_FAILED)
    expect(message()).toContain('Paste the credential instead.')
  })

  it.each([
    ['preview attachment', CAMERA_ACCESS_FAILED],
    ['playback', CAMERA_ACCESS_FAILED],
    ['detector construction', CAMERA_ACCESS_FAILED],
    ['detection', CAMERA_DETECTION_STOPPED],
  ] as const)('releases the camera through stop when %s fails', async (failure, text) => {
    if (failure === 'detector construction') {
      vi.stubGlobal('BarcodeDetector', class { constructor() { throw new Error('no detector') } })
    } else {
      stubDetector(failure === 'detection' ? vi.fn().mockRejectedValue(new Error('detector failed')) : vi.fn().mockResolvedValue([]))
    }
    if (failure === 'playback') play.mockRejectedValueOnce(new Error('play failed'))
    // The setter refuses the stream after permission resolves (TKT-620 A2-3). It accepts null.
    if (failure === 'preview attachment') srcSetter.mockImplementation((value) => { if (value) throw new Error('attach failed') })
    const { stream, stops } = twoTrackStream()
    stubMedia(vi.fn().mockResolvedValue(stream))
    render(<Harness />)
    await startCamera()
    expectStoppedOnce(stops)
    expect((screen.getByLabelText('Camera preview') as HTMLVideoElement).srcObject).toBeNull()
    if (failure === 'preview attachment') expect(play).not.toHaveBeenCalled()
    else expect(srcSetter).toHaveBeenLastCalledWith(null)
    expect(message()).toBe(text)
    expect(message()).toContain('Paste the credential instead.')
    expect(active()).toBe('idle')
    expect(frames.size).toBe(0)
  })

  // Stop removes only the ready guidance. A later stop, for example from a paste submit, keeps
  // the fallback that tells the operator to paste the credential (TKT-620 R3-3).
  it.each([
    ['missing detector', CAMERA_UNAVAILABLE],
    ['rejected permission', CAMERA_ACCESS_FAILED],
    ['missing preview', CAMERA_PREVIEW_UNAVAILABLE],
    ['detection', CAMERA_DETECTION_STOPPED],
  ] as const)('keeps the %s fallback message when the camera is stopped later', async (failure, text) => {
    if (failure !== 'missing detector') {
      stubDetector(failure === 'detection' ? vi.fn().mockRejectedValue(new Error('detector failed')) : vi.fn().mockResolvedValue([]))
    }
    stubMedia(failure === 'rejected permission'
      ? vi.fn().mockRejectedValue(new Error('denied'))
      : vi.fn().mockResolvedValue(twoTrackStream().stream))
    render(<Harness withVideo={failure !== 'missing preview'} />)
    await startCamera()
    expect(message()).toBe(text)
    act(() => camera.stop())
    expect(message()).toBe(text)
    expect(active()).toBe('idle')
  })

  it('starts under Strict Mode, whose effect replay runs the unmount cleanup once', async () => {
    stubDetector(vi.fn().mockResolvedValue([]))
    const { stream, stops } = twoTrackStream()
    stubMedia(vi.fn().mockResolvedValue(stream))
    render(<StrictMode><Harness /></StrictMode>)
    await startCamera()
    expect(active()).toBe('active')
    expect(message()).toBe(CAMERA_READY)
    expectNotStopped(stops)
  })
})
