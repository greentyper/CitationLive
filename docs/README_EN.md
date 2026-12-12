# CitationLive

[Русский](../README.md) · [Network safety (Russian)](SECURITY.md)

CitationLive adds Gemini Live to your speaker. Ask questions, set timers and control music. You can also connect Spotify, Google Calendar, Google Tasks and a personalized Google News feed.

**Tested on Harman Kardon Citation One MKIII (MK3).** Other models are unverified. Spotify is the only supported music service. Smart home controls are currently unavailable.

> **Before you start**, be aware that installation changes system files on the speaker. Use the exploit and CitationLive at your own risk. The author accepts no responsibility for device damage, data loss or other consequences.

## Quick start

You’ll need a Windows PC with Python 3.10+, the speaker’s IP address and a Gemini API key. Connect the PC and speaker to the same trusted network and extract the project archive.

1. Open `setup.bat` in the extracted folder and select **[2] English**.
2. For a complete one-step installation, choose **[1]** and follow the wizard. For separate steps, choose **[3]**, enter the speaker IP, enable network ADB through the exploit, then choose **[4]** to install CitationLive.
3. Enter your Gemini API key and choose a city for weather and local time. Keep the window open while the speaker reboots and the installer checks the Gemini Live connection.
4. After the connection check passes, say “Hey Google” and ask a question. If the installer reports that the files were installed but Gemini Live is unavailable, check your key and use option **[8]** to review DNS or proxy settings.

You can connect Spotify, Calendar, Tasks and News later.

**How do I know it worked?** The ADB check confirms the PC can reach the speaker. To test the microphone, Gemini and playback together, ask “Hey Google, what’s the weather today?” and wait for a spoken answer.

**Backup.** Before replacing files, the wizard saves the previous data to `%LOCALAPPDATA%\CitationLive\backups` on your PC and verifies the archive checksum. Installation stops if verification fails. The archive may contain a previous Gemini key and personal settings. Keep it out of public issue reports.

## What you need

- A Windows PC with Python 3.10 or later. Check your version in PowerShell with `python --version` or `py -3 --version`.
- The entire project archive extracted into one folder. Keep `setup.bat` alongside the project folders. ADB for Windows is included.
- Your speaker and PC on the same trusted network. Find the speaker IP address in your router’s device list.
- A Gemini API key from Google AI Studio. The wizard can open the key creation page. Users in Russia may need a VPN to access it.

## What’s in the package

| Component | Purpose |
| --- | --- |
| `setup.bat` | Opens language selection and the main menu. |
| `ADB-Exploit/` | An exploit that uses a firmware vulnerability to enable network ADB on the speaker. |
| `CitationLive/` | The installer, voice assistant and components for microphone capture, playback, Google services and Spotify. |

**Why is an exploit included?** Installation requires administrator (`root`) privileges on the speaker. On the tested model the exploit enables this access over the network. If network ADB already provides root access, you can skip the exploit. Enabling ADB alone does not install Gemini Live.

ADB access and CitationLive compatibility depend on different parts of the firmware. Even with root access, microphone capture and playback may behave differently on another model. If you tested a different model, [report your results](https://github.com/greentyper/CitationLive/issues) with the model and firmware version.

## Settings after installation

Open `setup.bat` again or run the following command in PowerShell from the project root. Replace `192.168.1.100` with your speaker’s IP address.

```powershell
python .\CitationLive\citation_tool.py run --ip 192.168.1.100 --lang en
```

| Option | Action |
| --- | --- |
| **[2]** | Check the ADB connection to the speaker. |
| **[4]** | Reinstall CitationLive. Confirming replaces your Gemini and city settings. |
| **[5]** | Pair Spotify by confirming the code shown by the wizard on the Spotify pairing page. |
| **[6]** | Connect Google Calendar and Tasks with OAuth. The wizard guides you through Google Cloud setup. |
| **[7]** | Manage the personalized Google News feed, including checking and clearing its saved session. |
| **[8]** | Configure DNS or a proxy for Gemini. |
| **[9]** | Select another speaker or change the IP address. |
| **[10]** | Sign in to Google News with Chrome or Edge. The wizard offers to install Playwright on first use. |
| **[11]** | Enable or disable CitationLive automatic updates. |
| **[12]** | Restore the stock software. |

After installation, the wizard offers automatic updates. If enabled, the speaker checks the `main` branch for a new `citationvoice` binary about every 6 hours. It waits until Gemini and Spotify are idle and restores the previous build if the new process fails to start. The rollback copy is kept only during the update. To update system components, download a fresh archive and use **[4]** from the new package.

## Return to stock software

Option **[12]** saves a copy of CitationLive on the speaker, reboots it and checks the stock services. Rollback and disabling network ADB are separate operations. [Check network access](SECURITY.md) after rollback.

## Check network ADB

ADB lets the installer copy files to the speaker and change settings. The bundled PC client and network access on the speaker are two separate parts of the connection.

> **Important.** On the tested model, anyone who can reach port `5555` has full access without a password. Keep this port off the public internet. [Disable network ADB](SECURITY.md) when you no longer need it.

1. Open `setup.bat` in the extracted folder. On the language screen, select **[2] English**.
2. In the main menu, select **[2] Check speaker connection**. Enter the speaker IP address without a port number.
3. **“Speaker is reachable”** means the wizard confirmed root access. You can skip ADB activation.

If you see **“No connection”**, check the IP address and Wi-Fi first. Use **[9]** to correct the address.

CitationLive code is licensed under MIT. See `docs/THIRD_PARTY.md` in the extracted distribution for bundled component licenses.
