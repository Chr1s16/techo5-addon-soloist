# Changelog

## v0.1.0

First public release.

- Spotify Connect through Spotify's Soloist engine, downloaded from Spotify at runtime.
- With volume sync off, Spotify's volume slider changes the music level with a smooth software gain and leaves the device volume alone. With volume sync on, the slider and the device volume stay in sync.
- `memory_mb` 40 and `tmp_mb` 8, so the add-on starts on a Dot with about 170 MB of memory available.
- The glibc runtime is unpacked into the state folder, because TECHO5 mounts the scratch folder `noexec`, and Soloist runs from memory.
- `install-manual.sh` and `uninstall-manual.sh` for low-storage Dots, where the setup page refuses the install because of its 80 MB reserve. Re-running the install script replaces the installed version in place, including a downgrade, and keeps the user id, settings and state.
