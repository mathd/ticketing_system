import { StrictMode, useLayoutEffect } from 'react'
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
    expect(message()).toBe(CAMERA_READY)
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

  it('delivers the first nonempty value once, after empty results each schedule one frame', async () => {
    const detect = vi.fn()
      .mockResolvedValueOnce([])
      .mockResolvedValueOnce([{ rawValue: '' }, { rawValue: 'not-first' }])
      .mockResolvedValueOnce([{ rawValue: 'ticket-1' }, { rawValue: 'ticket-2' }])
    stubDetector(detect)
    stubMedia(vi.fn().mockResolvedValue(twoTrackStream().stream))
    const onDetected = vi.fn()
    render(<Harness />)
    await startCamera(onDetected)
    expect(detect).toHaveBeenCalledOnce()
    expect(requestFrame).toHaveBeenCalledOnce()
    expect(onDetected).not.toHaveBeenCalled()

    await runFrame(lastFrame())
    expect(detect).toHaveBeenCalledTimes(2)
    expect(requestFrame).toHaveBeenCalledTimes(2)
    expect(onDetected).not.toHaveBeenCalled()

    await runFrame(lastFrame())
    expect(detect).toHaveBeenCalledTimes(3)
    expect(onDetected).toHaveBeenCalledOnce()
    expect(onDetected).toHaveBeenCalledWith('ticket-1')
    expect(requestFrame).toHaveBeenCalledTimes(2)
    expect(frames.size).toBe(0)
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

  it('does not activate a superseded start whose playback resumes late', async () => {
    const detect = vi.fn().mockResolvedValue([])
    stubDetector(detect)
    const first = twoTrackStream()
    const replacement = deferred<MediaStream>()
    stubMedia(vi.fn().mockResolvedValueOnce(first.stream).mockReturnValueOnce(replacement.promise))
    const firstPlay = deferred<void>()
    play.mockReturnValueOnce(firstPlay.promise)
    render(<Harness />)
    await startCamera()
    await startCamera()
    expectStoppedOnce(first.stops)
    await act(async () => { firstPlay.resolve(); await flush() })
    expect(active()).toBe('idle')
    expect(message()).toBe('')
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

  it('does not detect from a preview that was removed before the next frame', async () => {
    const detect = vi.fn().mockResolvedValue([])
    stubDetector(detect)
    stubMedia(vi.fn().mockResolvedValue(twoTrackStream().stream))
    const view = render(<Harness />)
    await startCamera()
    const pending = lastFrame()
    view.rerender(<Harness withVideo={false} />)
    await runFrame(pending)
    expect(detect).toHaveBeenCalledOnce()
  })

  it.each([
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
    const { stream, stops } = twoTrackStream()
    stubMedia(vi.fn().mockResolvedValue(stream))
    render(<Harness />)
    await startCamera()
    expectStoppedOnce(stops)
    expect(srcSetter).toHaveBeenLastCalledWith(null)
    expect(message()).toBe(text)
    expect(active()).toBe('idle')
    expect(frames.size).toBe(0)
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
