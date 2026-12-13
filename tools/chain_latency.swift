import AVFoundation
import CoreAudio
import Foundation

// Measures the delay of the whole chain by ear: Mac -> USB -> phone -> bridge
// -> AirAudio -> speakers -> air -> the Mac's microphone.
//
//   swift tools/chain_latency.swift [clicks] [seconds between clicks]
//
// It plays short clicks into the phone's USB speaker, each at an exact
// moment of the Mac's clock, records the microphone on the same clock, and
// prints for each click when it was heard. Nothing is played on the Mac's own
// speakers. Keep the room quiet and stop other playback into the phone: the
// click has to stand out. Defaults: 12 clicks, 3 s apart.
//
// What the number contains: everything after the Mac hands the sound to the
// USB device, up to the sound reaching the microphone (about 3 ms per metre
// of air). The Mac's own output and input latencies, as CoreAudio reports
// them, are taken out; what CoreAudio does not report (a few milliseconds)
// stays in. Several arrivals for one click are several speakers, or echoes.

let clicks = CommandLine.arguments.count > 1 ? Int(CommandLine.arguments[1]) ?? 12 : 12
let spacing = CommandLine.arguments.count > 2 ? Double(CommandLine.arguments[2]) ?? 3.0 : 3.0
let burstSeconds = 0.008, burstHz = 2000.0
// CHAIN_CHANNEL=left or right plays the click on that channel only, to tell
// a phone's two speakers apart.
let only = ProcessInfo.processInfo.environment["CHAIN_CHANNEL"] ?? ""

func devices() -> [AudioDeviceID] {
    var addr = AudioObjectPropertyAddress(mSelector: kAudioHardwarePropertyDevices, mScope: kAudioObjectPropertyScopeGlobal, mElement: kAudioObjectPropertyElementMain)
    var size: UInt32 = 0
    AudioObjectGetPropertyDataSize(AudioObjectID(kAudioObjectSystemObject), &addr, 0, nil, &size)
    var ids = [AudioDeviceID](repeating: 0, count: Int(size) / MemoryLayout<AudioDeviceID>.size)
    AudioObjectGetPropertyData(AudioObjectID(kAudioObjectSystemObject), &addr, 0, nil, &size, &ids)
    return ids
}
func uid(_ d: AudioDeviceID) -> String {
    var addr = AudioObjectPropertyAddress(mSelector: kAudioDevicePropertyDeviceUID, mScope: kAudioObjectPropertyScopeGlobal, mElement: kAudioObjectPropertyElementMain)
    var s: CFString = "" as CFString
    var size = UInt32(MemoryLayout<CFString>.size)
    withUnsafeMutablePointer(to: &s) { _ = AudioObjectGetPropertyData(d, &addr, 0, nil, &size, $0) }
    return s as String
}

// The phone's USB speaker: the one USB audio device on this Mac, or, if
// there are several, the one whose ID contains PHONE_AUDIO (part of the
// phone's maker or model name, as macOS shows it in Audio MIDI Setup).
func phoneDevice() -> AudioDeviceID? {
    let want = ProcessInfo.processInfo.environment["PHONE_AUDIO"] ?? ""
    let usb = devices().filter { uid($0).hasPrefix("AppleUSBAudioEngine:") && (want.isEmpty || uid($0).localizedCaseInsensitiveContains(want)) }
    if usb.count == 1 { return usb[0] }
    if usb.isEmpty { print(want.isEmpty ? "the Mac lists no USB audio device: is the phone plugged in and set up as a speaker?" : "no USB audio device matches PHONE_AUDIO=\(want)") }
    else { print("several USB audio devices; set PHONE_AUDIO to part of the phone's name, one of:"); usb.forEach { print("  " + uid($0).split(separator: ":").dropFirst().prefix(2).joined(separator: " ")) } }
    return nil
}

let engine = AVAudioEngine()
// CHAIN_OUTPUT=default plays the clicks on the Mac's default output instead
// of the phone: a check of this tool and of the room (the Mac's own speakers
// should read a few milliseconds, with echoes far weaker than the first arrival).
if ProcessInfo.processInfo.environment["CHAIN_OUTPUT"] != "default" {
    guard var phone = phoneDevice() else { exit(1) }
    let status = AudioUnitSetProperty(engine.outputNode.audioUnit!, kAudioOutputUnitProperty_CurrentDevice, kAudioUnitScope_Global, 0, &phone, UInt32(MemoryLayout<AudioDeviceID>.size))
    guard status == 0 else { print("could not select the phone's speaker: \(status)"); exit(1) }
}

let player = AVAudioPlayerNode()
engine.attach(player)
let outFormat = engine.outputNode.outputFormat(forBus: 0)
let playFormat = AVAudioFormat(standardFormatWithSampleRate: outFormat.sampleRate, channels: 2)!
engine.connect(player, to: engine.mainMixerNode, format: playFormat)

// One click: a short tone under a Hann window, about -6 dBFS.
let burstFrames = AVAudioFrameCount(burstSeconds * playFormat.sampleRate)
let burst = AVAudioPCMBuffer(pcmFormat: playFormat, frameCapacity: burstFrames)!
burst.frameLength = burstFrames
for i in 0..<Int(burstFrames) {
    let w = 0.5 - 0.5 * cos(2 * Double.pi * Double(i) / Double(burstFrames))
    let v = Float(0.5 * w * sin(2 * Double.pi * burstHz * Double(i) / playFormat.sampleRate))
    burst.floatChannelData![0][i] = only == "right" ? 0 : v
    burst.floatChannelData![1][i] = only == "left" ? 0 : v
}

// The microphone, with the host time of every buffer. It has an engine of its
// own: with the phone as the output of one shared engine the microphone tap
// stays silent unless the phone is also the Mac's default output (seen in
// testing). Both engines stamp their buffers with the same host clock.
let micEngine = AVAudioEngine()
let input = micEngine.inputNode
let micFormat = input.inputFormat(forBus: 0)
var chunks: [(host: UInt64, samples: [Float])] = []
let lock = NSLock()
input.installTap(onBus: 0, bufferSize: 2048, format: micFormat) { buffer, when in
    let n = Int(buffer.frameLength)
    let samples = Array(UnsafeBufferPointer(start: buffer.floatChannelData![0], count: n))
    lock.lock(); chunks.append((when.hostTime, samples)); lock.unlock()
}

do { try micEngine.start() } catch { print("the microphone did not start: \(error)"); exit(1) }
do { try engine.start() } catch { print("audio engine did not start: \(error)"); exit(1) }
player.play()

let outLatency = engine.outputNode.presentationLatency, inLatency = input.presentationLatency
print(String(format: "playing %d clicks %.1f s apart into the phone's speaker at %.0f Hz; microphone at %.0f Hz", clicks, spacing, playFormat.sampleRate, micFormat.sampleRate))
print(String(format: "CoreAudio reports %.1f ms output and %.1f ms input latency (taken out below)", outLatency * 1000, inLatency * 1000))
// Each click is placed about 300 ms ahead, on the player's own sample count
// read at that moment. Placing all of them at the start by clock time alone
// would let an early, rough estimate of the device's rate move the later ones.
// The first click waits two seconds, so that the device runs steadily.
let first = AVAudioTime.seconds(forHostTime: mach_absolute_time()) + 2.0
var sent: [Double] = []
for k in 0..<clicks {
    let t = first + Double(k) * spacing
    let wait = t - 0.3 - AVAudioTime.seconds(forHostTime: mach_absolute_time())
    if wait > 0 { Thread.sleep(forTimeInterval: wait) }
    guard let node = player.lastRenderTime, node.isSampleTimeValid, node.isHostTimeValid,
          let now = player.playerTime(forNodeTime: node) else { continue }
    let ahead = t - AVAudioTime.seconds(forHostTime: node.hostTime)
    let at = now.sampleTime + AVAudioFramePosition((ahead * playFormat.sampleRate).rounded())
    player.scheduleBuffer(burst, at: AVAudioTime(sampleTime: at, atRate: playFormat.sampleRate), options: [], completionHandler: nil)
    sent.append(t)
}
Thread.sleep(forTimeInterval: max(0, first + Double(clicks) * spacing + 0.3 - AVAudioTime.seconds(forHostTime: mach_absolute_time())))
engine.stop()
micEngine.stop()

// Matched filter: how much of the click's tone each millisecond of the
// recording holds, read at the buffer's own time stamps.
let sr = micFormat.sampleRate
let window = Int(burstSeconds * sr)
var cosT = [Float](repeating: 0, count: window), sinT = [Float](repeating: 0, count: window)
for i in 0..<window {
    let w = 0.5 - 0.5 * cos(2 * Double.pi * Double(i) / Double(window))
    cosT[i] = Float(w * cos(2 * Double.pi * burstHz * Double(i) / sr))
    sinT[i] = Float(w * sin(2 * Double.pi * burstHz * Double(i) / sr))
}
lock.lock(); let recorded = chunks; lock.unlock()
guard let start = recorded.first else { print("the microphone delivered nothing"); exit(1) }
// One continuous signal; a buffer that starts late against the count leaves a hole of zeros.
// Every buffer keeps its own time stamp: the microphone's real rate can differ
// from the nominal one (0.22 % in one test with its own engine), and counting
// samples from the first buffer alone would let that add up over the run.
let t0 = AVAudioTime.seconds(forHostTime: start.host)
var signal: [Float] = []
var holes = 0
var starts: [Int] = [], hosts: [Double] = []
for c in recorded {
    let host = AVAudioTime.seconds(forHostTime: c.host)
    let at = Int(((host - t0) * sr).rounded())
    if at > signal.count + 64 { holes += 1; signal.append(contentsOf: [Float](repeating: 0, count: at - signal.count)) }
    starts.append(signal.count); hosts.append(host)
    signal.append(contentsOf: c.samples)
}
// The buffer that holds a sample, and the sample's time on the Mac's clock.
func chunk(ofSample i: Int) -> Int {
    var lo = 0, hi = starts.count - 1
    while lo < hi { let mid = (lo + hi + 1) / 2; if starts[mid] <= i { lo = mid } else { hi = mid - 1 } }
    return lo
}
func time(ofSample i: Int) -> Double { let c = chunk(ofSample: i); return hosts[c] + Double(i - starts[c]) / sr }
// The sample that was recorded at a time on the Mac's clock.
func sample(atTime t: Double) -> Int {
    var lo = 0, hi = hosts.count - 1
    while lo < hi { let mid = (lo + hi + 1) / 2; if hosts[mid] <= t { lo = mid } else { hi = mid - 1 } }
    return starts[lo] + Int(((t - hosts[lo]) * sr).rounded())
}
let realRate = hosts.count > 1 ? Double(starts.last! - starts.first!) / (hosts.last! - hosts.first!) : sr
let step = Int(sr / 1000)
var envelope = [Float](repeating: 0, count: max(0, (signal.count - window) / step))
for e in 0..<envelope.count {
    var c: Float = 0, q: Float = 0
    let s = e * step
    for i in 0..<window { c += signal[s + i] * cosT[i]; q += signal[s + i] * sinT[i] }
    envelope[e] = (c * c + q * q).squareRoot()
}
let noise = envelope.sorted()[envelope.count / 2]
print(String(format: "recorded %.1f s, %d holes; noise level %.4f; microphone rate %.1f Hz by its time stamps (nominal %.0f)", Double(signal.count) / sr, holes, noise, realRate, sr))

var firsts: [Double] = []
for (k, t) in sent.enumerated() {
    // The moment this click left the Mac, on the Mac's clock, and where the
    // recording holds that moment (one envelope value per step samples).
    let leftTime = t + outLatency + inLatency
    let leftIndex = sample(atTime: leftTime) / step
    let from = max(0, leftIndex + (ProcessInfo.processInfo.environment["CHAIN_OUTPUT"] == "default" ? -5 : 20)), to = min(envelope.count, leftIndex + Int(min(spacing * 1000 - 50, 2500)))
    guard from < to else { continue }
    let peak = envelope[from..<to].max() ?? 0
    let threshold = max(12 * noise, peak * 0.25)
    var arrivals: [(Double, Float)] = []
    var i = from
    while i < to {
        if envelope[i] > threshold {
            var best = i
            for j in i..<min(to, i + 25) where envelope[j] > envelope[best] { best = j }
            arrivals.append(((time(ofSample: best * step) - leftTime) * 1000, envelope[best]))
            i = best + 25
        } else { i += 1 }
    }
    if peak < 12 * noise { arrivals = [] }
    let text = arrivals.prefix(5).map { String(format: "%.0f ms (%.3f)", $0.0, $0.1) }.joined(separator: "  ")
    print(String(format: "click %2d: %@", k + 1, arrivals.isEmpty ? "not heard" : text))
    if let a = arrivals.first { firsts.append(a.0) }
}
if !firsts.isEmpty {
    let s = firsts.sorted()
    print(String(format: "delay to the first arrival: median %.0f ms, range %.0f to %.0f ms, heard %d of %d clicks", s[s.count / 2], s.first!, s.last!, s.count, sent.count))
} else {
    print("no click was heard: is AirAudio streaming, and is the click loud enough?")
}
