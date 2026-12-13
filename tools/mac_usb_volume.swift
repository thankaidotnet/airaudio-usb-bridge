import CoreAudio
import Foundation
// Reads or sets the Mac's output volume for the phone's USB speaker without making it the default device.
// A bit-for-bit check needs 1.0: once it was 0.065, which attenuated everything by about 21 dB.
// usage: swift tools/mac_usb_volume.swift            -> prints the volume of the phone's USB speaker
//        (the one USB audio device, or the one whose ID contains $PHONE_AUDIO)
//        swift tools/mac_usb_volume.swift <0.0-1.0>  -> sets it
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
guard let dev = phoneDevice() else { exit(1) }
for element in [UInt32(0), 1, 2] {
    var addr = AudioObjectPropertyAddress(mSelector: kAudioDevicePropertyVolumeScalar, mScope: kAudioDevicePropertyScopeOutput, mElement: element)
    guard AudioObjectHasProperty(dev, &addr) else { print("element \(element): no volume control"); continue }
    var v: Float32 = 0
    var size = UInt32(MemoryLayout<Float32>.size)
    AudioObjectGetPropertyData(dev, &addr, 0, nil, &size, &v)
    var settable: DarwinBoolean = false
    AudioObjectIsPropertySettable(dev, &addr, &settable)
    print("element \(element): volume \(v) settable \(settable.boolValue)")
    if CommandLine.arguments.count > 1, let want = Float32(CommandLine.arguments[1]), settable.boolValue {
        var w = want
        let r = AudioObjectSetPropertyData(dev, &addr, 0, nil, size, &w)
        print("element \(element): set to \(want) -> status \(r)")
    }
}
var maddr = AudioObjectPropertyAddress(mSelector: kAudioDevicePropertyMute, mScope: kAudioDevicePropertyScopeOutput, mElement: 0)
if AudioObjectHasProperty(dev, &maddr) { var m: UInt32 = 0; var size = UInt32(MemoryLayout<UInt32>.size); AudioObjectGetPropertyData(dev, &maddr, 0, nil, &size, &m); print("mute \(m)") }
