import { useCallback, useLayoutEffect, useRef, useState } from 'react'

type BarcodeDetectorInstance = { detect(source: HTMLVideoElement): Promise<Array<{ rawValue?: string }>> }
type BarcodeDetectorConstructor = new (options: { formats: string[] }) => BarcodeDetectorInstance
declare global { interface Window { BarcodeDetector?: BarcodeDetectorConstructor } }

export const CAMERA_UNAVAILABLE = 'Camera QR detection is unavailable in this browser. Paste the credential instead.'
export const CAMERA_ACCESS_FAILED = 'Camera access was unavailable. Paste the credential instead.'
export const CAMERA_PREVIEW_UNAVAILABLE = 'Camera preview was unavailable. Paste the credential instead.'
export const CAMERA_DETECTION_STOPPED = 'Camera QR detection stopped unexpectedly. Paste the credential instead.'
export const CAMERA_READY = 'Point the camera at a ticket QR code.'

export type ScannerCamera = {
  videoRef: React.RefObject<HTMLVideoElement | null>
  cameraActive: boolean
  cameraMessage: string
  clearCameraMessage: () => void
  // Starts a new camera generation. onDetected receives the first non-blank QR value, unchanged, once.
  start: (onDetected: (value: string) => void) => Promise<void>
  // Stable for the life of the component. Invalidates the current generation and releases its camera.
  stop: () => void
}

// The camera resources of one scanner page: the preview, its stream, the pending frame and the
// generation that owns them. A start, a stop or an unmount moves the generation on. Work that
// awaits permission, playback or detection checks its generation when it resumes, because
// stopping a track or canceling a frame cannot settle a promise that is already pending.
export function useScannerCamera(): ScannerCamera {
  const videoRef = useRef<HTMLVideoElement>(null)
  const stream = useRef<MediaStream | null>(null)
  // The preview element that the stream is attached to.
  const preview = useRef<HTMLVideoElement | null>(null)
  const frame = useRef<number | null>(null)
  const generation = useRef(0)
  const mounted = useRef(true)
  const [cameraActive, setCameraActive] = useState(false)
  const [cameraMessage, setCameraMessage] = useState('')

  // Cancels the pending frame, stops every owned track and detaches the owned stream from its preview.
  const release = useCallback(() => {
    if (frame.current !== null) cancelAnimationFrame(frame.current)
    frame.current = null
    const media = stream.current
    const element = preview.current
    stream.current = null
    preview.current = null
    if (!media) return
    media.getTracks().forEach((track) => track.stop())
    if (element && element.srcObject === media) element.srcObject = null
  }, [])

  const stop = useCallback(() => {
    generation.current += 1
    release()
    if (!mounted.current) return
    setCameraActive(false)
    // The ready guidance describes a running camera, so it goes when the camera stops. A fallback
    // message stays, because it tells the operator to paste the credential (TKT-620 R3-3).
    setCameraMessage((current) => (current === CAMERA_READY ? '' : current))
  }, [release])

  const clearCameraMessage = useCallback(() => setCameraMessage(''), [])

  const start = useCallback(async (onDetected: (value: string) => void) => {
    if (!window.BarcodeDetector || !navigator.mediaDevices?.getUserMedia) {
      setCameraMessage(CAMERA_UNAVAILABLE)
      return
    }
    // This start supersedes every earlier one. It releases an attached stream now, so a pending
    // permission prompt or playback cannot keep the earlier camera running (TKT-620 D3).
    const gen = (generation.current += 1)
    release()
    setCameraActive(false)
    const isStale = () => !mounted.current || generation.current !== gen

    let media: MediaStream
    try {
      media = await navigator.mediaDevices.getUserMedia({ video: { facingMode: 'environment' } })
    } catch {
      // This start already released the earlier camera, and a rejected request owns no stream,
      // so there is nothing to stop (TKT-620 R2-5).
      // A late rejection leaves the current preview and its message alone.
      if (isStale()) return
      setCameraMessage(CAMERA_ACCESS_FAILED)
      return
    }
    if (isStale()) {
      // Never attached, so release() cannot reach it. Stop every track this start acquired.
      media.getTracks().forEach((track) => track.stop())
      return
    }
    const element = videoRef.current
    if (!element) {
      media.getTracks().forEach((track) => track.stop())
      setCameraMessage(CAMERA_PREVIEW_UNAVAILABLE)
      return
    }

    try {
      stream.current = media
      preview.current = element
      element.srcObject = media
      await element.play()
    } catch {
      // A stale start was already released by whatever made it stale.
      if (isStale()) return
      stop()
      setCameraMessage(CAMERA_ACCESS_FAILED)
      return
    }
    // Checked as soon as playback resumes, so a superseded start builds no detector.
    if (isStale()) return

    let detector: BarcodeDetectorInstance
    try {
      detector = new window.BarcodeDetector({ formats: ['qr_code'] })
    } catch {
      stop()
      setCameraMessage(CAMERA_ACCESS_FAILED)
      return
    }

    setCameraActive(true)
    setCameraMessage(CAMERA_READY)
    // One detection is in flight per generation: the next frame is scheduled only after a result.
    const detect = async () => {
      frame.current = null
      const source = videoRef.current
      if (isStale() || !source) return
      let codes: Array<{ rawValue?: string }>
      try {
        codes = await detector.detect(source)
      } catch {
        if (isStale()) return
        stop()
        setCameraMessage(CAMERA_DETECTION_STOPPED)
        return
      }
      if (isStale()) return
      // The first result with non-whitespace text, in detector order. It is delivered unchanged.
      const value = codes.find(({ rawValue }) => rawValue?.trim())?.rawValue
      if (value) {
        onDetected(value)
        return
      }
      frame.current = requestAnimationFrame(() => { void detect() })
    }
    void detect()
  }, [release, stop])

  // A layout effect, so its cleanup runs in the commit that removes the component. A passive
  // cleanup runs later, and a permission, playback or detection result that settles in that gap
  // would still see a live generation and could deliver a value (TKT-620 R1-1).
  useLayoutEffect(() => {
    // Set on every mount. Strict Mode replays this effect after its cleanup in development.
    mounted.current = true
    return () => {
      mounted.current = false
      stop()
    }
  }, [stop])

  return { videoRef, cameraActive, cameraMessage, clearCameraMessage, start, stop }
}
