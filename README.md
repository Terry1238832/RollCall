# RollCall

[中文](README.zh.md)

Copies the photos on your iPhone to a Windows PC, then tells you whether every one of them arrived. If some did not, it says which ones and why.

![RollCall after an export: 1,279 arrived, 89 missing, with the reasons](docs/window.png)

Copying iPhone photos in Explorer can stop halfway, and nothing tells you what is missing. Photos that iCloud has moved off the phone never show up at all. RollCall reads the phone's own album list first and calls the roll against it.

## Use it

1. Install [Apple Devices](https://apps.microsoft.com/detail/9NP83LWLPZ9K) from the Microsoft Store and open it once. Windows needs it to talk to an iPhone.
2. Download [RollCall.exe](https://github.com/Terry1238832/RollCall/releases/latest/download/RollCall.exe) and run it. There is nothing to install.
3. Connect the iPhone with a cable, unlock it, tap Trust, and choose Export.

The exe is not signed, so Windows may warn you the first time. No phone at hand? The first screen has a demo.

## Tips while exporting

- **iPhone lock screen**: Brief auto-locking after export starts generally does not interrupt an active transfer, but staying locked for more than **1 hour** may trigger iOS USB Restricted Mode and disconnect the cable. For long exports, enable **Settings → Face ID & Passcode → Allow Access When Locked → Accessories**, or temporarily set Auto-Lock to **Never** with low screen brightness. If RollCall pauses and asks you to unlock, simply unlock the phone to resume—nothing already copied is lost.
- **Windows lock screen (`Win + L`)**: Pressing `Win + L` to lock Windows is safe. RollCall keeps the PC from sleeping automatically and continues copying in the background. Do **not** close a laptop lid, manually trigger Sleep/Hibernate, or unplug the cable, and keep laptops plugged into power.
- **Local proxies & live updates**: The window streams live speed and progress over `127.0.0.1`. If you run a proxy tool, bypass `127.0.0.1` for instant updates (a polling fallback also keeps the window updating if SSE is buffered).
- **Large videos & verification**: Every file is read back from disk for SHA-256 verification before a photo is marked arrived. While a large video is transferring or verifying, watch the live speed chart, total bytes transferred, and active-file progress bar to confirm ongoing activity.
- **Saving to an external drive**: a drive formatted as FAT32 cannot hold files over 4 GB. RollCall skips and lists such videos and copies everything else. Drives with NTFS or exFAT have no such limit.

## What it does

- Each square is one photo or video: arrived, not yet, only in iCloud, smaller copy only, or failed. In a very large album a square stands for a few, and the window says so.
- Each square has the colour of the sky when it was taken: violet at night, blue at noon, orange at dusk. The wall is your years, day by day.
- While you wait, it tells you small things from the album list: the oldest photo, this day in other years, the day with the most. All of it is worked out on your PC from dates and counts, and leaves out the Hidden album.
- When everything is here, you can save the wall as a picture. It has the colours, not your photos.
- Every file is read back from the disk after writing and compared with what the phone sent.
- "All are here" appears only when every item in the album is on the PC in its original size. If the album list can't be read, it never says so.
- Pull the cable and plug it back in: it goes on, and a large video goes on from where it stopped. Reopening the app copies only what is left.
- When it is through, it looks whether the album on the phone has changed meanwhile. If so, it counts once more and brings the new photos too, and only then can it say "All are here".
- The count is kept in the app's own settings folder, not among your photos. The next time, an unchanged album need not be counted again, and with a lot left to copy it simply goes on from the last count.
- Live Photo clips, edited versions and edit data come along, under the same name as their photo.
- It never overwrites a file, and it cannot delete or change anything on the phone. The code for that does not exist.
- Everything stays on your PC. The app makes no internet connections. Only when you click "Get Apple Devices" does it open the Store, and only when you click "Buy the author a coffee" does it open your browser.

## Status

Version 0.3. The tests run against a simulated iPhone that speaks the real USB protocol, on Linux, under Wine and on Windows. Large albums were tried in simulation: a 5 GB video cut off after 4 GB and continued, 30,000 files copied from start to finish, and the counting and the window with 400,000 to 500,000 photos, with the phone changing its album all the while. So far it has been tried on one real iPhone: iPhone19,7 (Apple's model identifier) with iOS 27.2.1 and 27.3.1, on Windows 11. That was over 20,000 photos and videos, 98 GB, stopped partway and finished the next day, and everything arrived. With version 0.3, while it brought the 435 files added since, the cable was pulled in the middle of a 495 MB video and plugged in again ten seconds later: it went on where it had stopped, and everything arrived. Those 435 files were compared with the ones on the phone byte by byte, and all were the same. Other models and iOS versions, and a phone that stays locked for long mid-copy, have not been tried on a real phone. If it gets stuck, open an issue and attach the text behind the Log link.

## Limits

- Photos that are only in iCloud can't be copied over the cable. RollCall lists them and explains how to bring them back to the phone.
- Whether a copy on the phone is reduced is judged by comparing its size with the original size in the album list.
- Shared albums are not counted, nor are photos sent to you in Messages that you never saved. The window and the report say how many there are.

## Build

`./build.sh` on any system with Go 1.26 or later. `go test ./...` runs the tests. On Linux, `go run . -demo missing` starts the demo and prints its address.

## Support the author

RollCall is free. If it helped, you can [buy the author a coffee](https://afdian.com/a/rollcall) on Afdian (爱发电). It unlocks nothing extra.

MIT license.
