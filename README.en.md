# Yandex Station Street Bluetooth stereo pair — Snapcast and Alisa Voice

[Русский](README.md) | **English**

**An experimental DIY stereo pair built from two Yandex Station Street speakers (Mango / ARMv7), with Bluetooth A2DP input and separate left and right audio channels.** The project integrates with an already installed Alisa Voice port. The Russian product name is **Яндекс Станция Стрит**.

A phone or computer sends stereo audio over Bluetooth to the first speaker. The project captures decoded audio, distributes it to both speakers through Snapcast over the local network, and uses ALSA routes to select the left or right channel.

> **Unofficial, hardware-specific and experimental — not a universal one-click installer.** You need root/SSH access to your own devices, compatible firmware and a prepared environment. This repository contains sanitized source code, tests and documentation, not firmware images, credentials, personal device settings or the installed voice components.

## Does this provide stereo playback from a Bluetooth source?

This project implements that route for two Station Street speakers: **Bluetooth into the first speaker, local-network delivery between the speakers, left/right channel separation at playback.** It is not a Bluetooth-only link between the two speakers and does not claim to implement the factory stereo-pair protocol.

The implementation and measurements below are reported from the experimental pair. They are not independent certification or a guarantee that an arbitrary pair or firmware version will work without adaptation.

## Audio path

```text
Phone / computer
      │ Bluetooth A2DP stereo
      ▼
First Station Street: BlueALSA → media process
                                │ pcm-tee
                                ▼
                         local Unix socket
                                │ pcm-bridge
                                ▼
                  Snapserver on the first speaker
                         ┌──────┴──────┐
                         ▼             ▼ local network / Wi-Fi
                    Snapclient     Snapclient
                         │             │
                      ALSA L        ALSA R
                         │             │
                    First speaker  Second speaker
```

A2DP is the Bluetooth profile used for stereo music. Snapcast distributes audio to players on a shared timeline. ALSA is the Linux audio subsystem; its route configuration selects the channel for each speaker.

Both speakers play Bluetooth stereo through Snapclient. The tee suppresses only the local copy of verified A2DP capture buffers, while the ordinary ALSA playback routes pass through. The global ALSA configuration is not replaced.

No separate always-on computer is required for the stereo transport: Snapserver runs on the first speaker. The existing voice installation may have its own external dependencies, which this repository does not install or configure.

## Implemented components

- Incoming Bluetooth audio capture, **not speaker microphone recording**.
- Local PCM bridge with format, stream-generation and block-age checks. PCM means uncompressed digital audio samples.
- Bounded TCP write retries, including temporary backpressure while filling short gaps with silence; no unlimited audio queue.
- Separate left/right ALSA routes and playback processes.
- Lifecycle controller with local Voice readiness checks, process identity checks, bounded recovery and rollback. A valid same-session Bluetooth generation change can reopen the bridge TCP connection without restarting Voice.
- Optional [readiness watcher](bt-ready/README.md) and [Bluetooth microphone policy](bt-mic/README.md). The microphone package ships disabled when built: it mutes on connection, and **can override a manual mute** on startup without a source or on the last disconnect. It controls logical mute; it does not record microphone audio.
- Per-channel software gain adjustment independent of manual volume controls.
- macOS measurement tool that plays through the actual Bluetooth stereo path and measures with the built-in microphone. Microphone audio remains in memory; reports contain numeric results rather than audio recordings.

## Reported validation and limitations

| Item | Result / scope |
|---|---|
| Hardware | Two Yandex Station Street speakers, Mango platform, ARMv7 |
| Experimental firmware | `0.376.1.20.4861173338.20261116.100` — vendor build version, not a device identifier |
| Measurement path | Mac → Bluetooth → capture → bridge → Snapcast → both speakers |
| Baseline acoustic comparison | Completed at 60%, 70% and 80% manual volume, three accepted L/R pairs per level |
| Applied gain on the experimental pair | Left `0.934`, right `1.0` |
| Acoustic measurement after applying gain | **Not performed; matching within ±1% is not confirmed** |
| 40% and 50% levels | No complete accepted measurement series; no extrapolation to these levels |
| Long-term stability / other firmware | No universal guarantee |
| Public source export | Requires configuration for your devices; not a byte-for-byte copy of the private installed package |

Bluetooth stereo playback and voice-client readiness are separate checks. **This project does not claim to send all Alisa/Voice responses or all built-in music services to the second speaker.** Process status and transport counters are not substitutes for listening checks of sound, channel assignment and synchronization.

Inter-speaker synchronization is also not a measurement of end-to-end Bluetooth latency. This publication makes no measured low-latency guarantee for video or gaming.

## Calibration

The experimental baseline found the left channel approximately **7% higher in acoustic RMS** than the right channel. RMS is the root-mean-square signal amplitude over a measurement window, not an absolute sound-pressure-level measurement or a direct measure of perceived loudness.

A gain of **0.934**, approximately **−0.59 dB**, was applied to the left playback route; the right route remained at 1.0. This is specific to that pair and measurement geometry, **not a universal factory correction for Station Street**.

Start with **1.0 / 1.0** on your own pair. Keep the microphone position fixed and speaker distances comparable, use a quiet room, alternate the same signal between left and right, and reject weak, contaminated or mistimed measurements. Verify transport health separately. A tone played directly on a speaker using SSH/`aplay` bypasses the Bluetooth path and is not a substitute for this test.

Manual volume is saved and restored by the measurement workflow. The gain correction does not lock the user's volume setting. An already open ALSA playback stream must reopen its route to use a changed configuration.

The applied configuration was checked, but **no independent post-correction acoustic sweep was performed**. The ±1% target must not be presented as achieved.

- [Sanitized baseline ratios (CSV)](docs/calibration-baseline.csv)
- [Detailed methodology, results and limitations (Russian)](docs/CALIBRATION.md)

## Source layout and offline tests

| Directory / file | Purpose |
|---|---|
| `pcm-tee/` | Audio capture module, numeric diagnostics, synthetic tests |
| `pcm-bridge/` | Local audio bridge and transport regression tests |
| `permanent/` | Lifecycle controller and tests; device configuration and build hashes are required |
| `bt-mic/`, `bt-ready/` | Optional microphone and readiness watchers with offline tests |
| `calibration/` | Level estimation, measurement quality checks and Mac Bluetooth measurement tool |
| `snapcast/` | Channel-routing configuration and external dependency notes |
| `scripts/` | Offline test runner and helper build scripts |
| `run-client.c`, `check-alsa-silent.c` | Playback launcher and route-check helpers |

With a C compiler, Go and a Python environment containing the calibration dependencies, run the offline checks from the repository root:

```sh
PYTHON=python3 sh scripts/test_offline.sh
```

The sanitized export passed the offline test runner before publication. Export tests do not establish microphone switching on a device, cold boot, audible playback or connection-to-audio latency. Component setup and build instructions are currently in Russian; follow them before attempting device installation. **Do not run hardware scripts with example settings.**

## Setup, privacy and security

- Obtain authorized root/SSH access separately; rooting, initial firmware installation and account setup are not included.
- Configure your own device roles, local addresses, SSH host keys and compatible voice installation. Keep personal configuration outside public Git history.
- Build for the target ARM ABI and update the expected hashes for your artifacts; do not disable integrity checks to bypass build differences.
- Verify recovery before enabling automatic startup. Updating a file does not prove the running process has loaded it.
- Use a controlled local network. The described Snapcast transport is not encrypted or cryptographically authenticated; IP filtering is not protection against address spoofing on an untrusted network. Do not expose stream or control ports to the Internet.
- Raw hardware logs can contain addresses and device identifiers even when they contain no audio. Publish only sanitized numeric results.

Further documentation (Russian): [architecture](docs/ARCHITECTURE.md), [setup and recovery](docs/SETUP.md), [privacy](docs/PRIVACY.md), [dependencies](docs/DEPENDENCIES.md).

## License

Original project source and documentation are distributed under the [MIT License](LICENSE). External components retain their own licenses and notices. Snapcast sources/binaries, vendor firmware and voice-client authorization are not bundled in this repository.
