import android.media.AudioAttributes;
import android.media.AudioFormat;
import android.media.AudioTimestamp;
import android.media.AudioTrack;
import android.os.Build;
import java.io.FileDescriptor;
import java.io.FileInputStream;
import java.io.IOException;
import java.io.InputStream;
import java.lang.reflect.Method;
import java.util.Locale;

// The phone player of pcm-bridge ("Play on this phone"): plays raw PCM from
// stdin (48000 Hz, signed 16-bit little endian, stereo, no header) on
// whatever Android routes media to. It runs without an app:
//
//   CLASSPATH=/path/pcm-monitor.jar app_process / Monitor [options]
//
// It reads 5 ms blocks (960 bytes) and writes them to an AudioTrack, keeping
// the low point of the sound waiting in the track at a cushion (Level). End
// of stdin ends it at once. Once a second it prints one line of key=value
// pairs on stdout.
// Exit status: 0 at the end of stdin or of the self-test, 1 on an unexpected
// error, 2 for wrong options, 3 when the audio output cannot be opened on
// this phone, 4 when the output stops taking sound.
public final class Monitor {
    static final int RATE = Level.RATE, BLOCK = Level.BLOCK, BLOCK_BYTES = BLOCK * 4;
    static final int EXIT_ERROR = 1, EXIT_USAGE = 2, EXIT_NO_OUTPUT = 3, EXIT_OUTPUT_LOST = 4;

    static final String USAGE = String.join("\n",
        "usage: app_process / Monitor [options] < pcm",
        "  --self-test          play 2 s of silence at zero volume, print the line, exit",
        "  --seconds S          length of the self-test (2)",
        "  --low-latency on|off ask for Android's fast path (on); the track is kept either way",
        "  --buffer-ms N        the track's buffer (300, 100 before Android 12, or Android's minimum if larger)",
        "  --cushion-ms X       the low point kept in the track (fast path 6, ordinary 10); --target-ms is the same",
        "  --cushion-max-ms X   the most an underrun raises the cushion to, 5 ms at a time (40)",
        "  --high-ms X          drop when the low point is this far above the cushion (40, or two head steps)",
        "  --band-ms X          the smoothed low point this far off takes fine steps (1, 2)",
        "  --stats-ms N         interval of the stats line (1000)");

    static final class Usage extends Exception {
        Usage(String m) {
            super(m);
        }
    }

    static final class NoOutput extends Exception {
        NoOutput(String m, Throwable cause) {
            super(m, cause);
        }
    }

    static final class OutputLost extends Exception {
        OutputLost(String m) {
            super(m);
        }
    }

    boolean selfTest, lowLatency = true;
    double seconds = 2, bufferMs;
    int statsMs = 1000;
    final Level.Settings settings = new Level.Settings();

    AudioTrack track;
    boolean fast;
    int capacity;
    Level level;
    long written, full, measured, headReadAt;
    Method latencyMethod;
    final AudioTimestamp stamp = new AudioTimestamp();

    public static void main(String[] args) {
        int code;
        try {
            code = new Monitor().run(args);
        } catch (Usage e) {
            System.err.println("error: " + e.getMessage());
            System.err.println(USAGE);
            code = EXIT_USAGE;
        } catch (NoOutput e) {
            System.err.println("error: cannot open the audio output: " + e.getMessage());
            code = EXIT_NO_OUTPUT;
        } catch (OutputLost e) {
            System.err.println("error: " + e.getMessage());
            code = EXIT_OUTPUT_LOST;
        } catch (Throwable e) {
            System.err.println("error: " + e);
            code = EXIT_ERROR;
        }
        System.out.flush();
        System.err.flush();
        System.exit(code);
    }

    void parse(String[] args) throws Usage {
        for (int i = 0; i < args.length; i++) {
            String a = args[i];
            if (a.equals("--self-test")) {
                selfTest = true;
                continue;
            }
            if (i + 1 >= args.length) {
                throw new Usage("unknown option or missing value: " + a);
            }
            String v = args[++i];
            switch (a) {
                case "--seconds": seconds = number(a, v, 0.1, 3600); break;
                case "--low-latency":
                    if (!v.equals("on") && !v.equals("off")) {
                        throw new Usage("--low-latency takes on or off");
                    }
                    lowLatency = v.equals("on");
                    break;
                case "--buffer-ms": bufferMs = number(a, v, 5, 2000); break;
                case "--cushion-ms":
                case "--target-ms": settings.cushionMs = number(a, v, 0.1, 1000); break;
                case "--cushion-max-ms": settings.cushionMaxMs = number(a, v, 0.1, 1000); break;
                case "--high-ms": settings.highMs = number(a, v, 1, 2000); break;
                case "--band-ms": settings.bandMs = number(a, v, 0.05, 100); break;
                case "--stats-ms": statsMs = (int) number(a, v, 100, 60000); break;
                default: throw new Usage("unknown option: " + a);
            }
        }
    }

    static double number(String name, String v, double least, double most) throws Usage {
        double d;
        try {
            d = Double.parseDouble(v);
        } catch (NumberFormatException e) {
            throw new Usage(name + " takes a number, not " + v);
        }
        if (!(d >= least && d <= most)) {
            throw new Usage(name + " must be " + least + " to " + most);
        }
        return d;
    }

    int run(String[] args) throws Exception {
        parse(args);
        try {
            android.os.Process.setThreadPriority(android.os.Process.THREAD_PRIORITY_URGENT_AUDIO);
        } catch (RuntimeException e) {
            System.err.println("note: urgent audio priority not set: " + e);
        }
        open();
        try {
            track.setVolume(selfTest ? 0f : 1f);
            track.play();
        } catch (RuntimeException e) {
            track.release();
            throw new NoOutput("the track did not start: " + e, e);
        }
        Thread stats = new Thread(this::statsLoop, "stats");
        stats.setDaemon(true);
        stats.start();
        InputStream in = selfTest ? null : new FileInputStream(FileDescriptor.in);
        byte[] raw = new byte[BLOCK_BYTES];
        short[] block = new short[BLOCK * 2], out = new short[(BLOCK + 1) * 2];
        short[] zeros = new short[2 * Math.max(capacity, BLOCK)]; // a pad never exceeds the buffer
        long blocks = selfTest ? Math.round(seconds * RATE / BLOCK) : Long.MAX_VALUE;
        long due = System.nanoTime(), lastBlock = 0;
        for (long b = 0; b < blocks; b++) {
            if (in == null) { // the self-test's silence, a block every 5 ms
                due += BLOCK * 1_000_000_000L / RATE;
                long wait = due - System.nanoTime();
                if (wait > 0) {
                    Thread.sleep(wait / 1_000_000, (int) (wait % 1_000_000));
                }
            } else if (!readFully(in, raw)) {
                break;
            } else {
                for (int i = 0; i < BLOCK * 2; i++) {
                    block[i] = (short) ((raw[2 * i] & 0xff) | raw[2 * i + 1] << 8);
                }
            }
            long now = System.nanoTime();
            int gap = b == 0 ? 0 : (int) Math.min(Integer.MAX_VALUE, (now - lastBlock) * RATE / 1_000_000_000L);
            lastBlock = now;
            int pending = 0;
            if (in != null) {
                try {
                    pending = in.available() / 4;
                } catch (IOException e) {
                    pending = 0;
                }
            }
            synchronized (this) {
                long h = played();
                int advance = (int) Math.min(Integer.MAX_VALUE, h - measured);
                measured = h;
                level.next((int) Math.min(Integer.MAX_VALUE, Math.max(0, written - h)), pending, advance, gap, track.getUnderrunCount(), BLOCK);
                if (level.stalled()) {
                    throw new OutputLost("the playback head stood still for 3 s while sound waited");
                }
                if (level.pad > 0) {
                    write(zeros, level.pad);
                }
                int n = level.render(block, BLOCK, out);
                if (n > 0) {
                    write(out, n);
                }
            }
        }
        synchronized (this) {
            System.out.println(statsLine());
            System.out.flush();
            // At once: what is still in the track is not played out.
            track.pause();
            track.flush();
            track.release();
        }
        return 0;
    }

    static boolean readFully(InputStream in, byte[] b) throws IOException {
        int o = 0;
        while (o < b.length) {
            int n = in.read(b, o, b.length - o);
            if (n < 0) {
                return false;
            }
            o += n;
        }
        return true;
    }

    // open asks for the fast path and keeps the track whether Android grants
    // it or not: a refused track stays on the output that offers the fast
    // path, as an ordinary track (on the test phone 20 ms steps, against the
    // deep-buffer output's 40 ms that a track without the request gets). The
    // buffer holds lumps of input of up to 100 ms on top of the largest
    // cushion and step; the level rule, not the buffer, sets the delay.
    void open() throws NoOutput {
        try {
            int min = AudioTrack.getMinBufferSize(RATE, AudioFormat.CHANNEL_OUT_STEREO, AudioFormat.ENCODING_PCM_16BIT);
            if (min <= 0) {
                throw new NoOutput("Android gives no buffer size for 48000 Hz stereo (" + min + ")", null);
            }
            // Before Android 12 a track starts only when its buffer is full,
            // so there the buffer stays small: every start fills it.
            double ms = Build.VERSION.SDK_INT >= 31 ? Level.BUFFER_MS : Level.BUFFER_OLD_MS;
            int frames = bufferMs > 0 ? Level.frames(bufferMs) : Math.max(min / 4, Level.frames(ms));
            track = build(lowLatency, frames);
            fast = lowLatency && track.getPerformanceMode() == AudioTrack.PERFORMANCE_MODE_LOW_LATENCY;
            capacity = track.getBufferCapacityInFrames();
            int threshold = 0;
            if (Build.VERSION.SDK_INT >= 31) {
                try {
                    threshold = track.setStartThresholdInFrames(Math.max(1, Level.startFor(fast, settings)));
                } catch (RuntimeException e) {
                    System.err.println("note: start threshold not set: " + e);
                }
            }
            level = Level.make(fast, settings, capacity, threshold);
        } catch (NoOutput e) {
            throw e;
        } catch (RuntimeException | LinkageError e) {
            if (track != null) {
                track.release();
            }
            throw new NoOutput(e.toString(), e);
        }
        try {
            latencyMethod = AudioTrack.class.getMethod("getLatency");
        } catch (ReflectiveOperationException | RuntimeException e) {
            latencyMethod = null;
        }
    }

    static AudioTrack build(boolean lowLatency, int frames) {
        AudioTrack.Builder b = new AudioTrack.Builder()
            .setAudioAttributes(new AudioAttributes.Builder()
                .setUsage(AudioAttributes.USAGE_MEDIA)
                .setContentType(AudioAttributes.CONTENT_TYPE_MUSIC)
                .build())
            .setAudioFormat(new AudioFormat.Builder()
                .setSampleRate(RATE)
                .setEncoding(AudioFormat.ENCODING_PCM_16BIT)
                .setChannelMask(AudioFormat.CHANNEL_OUT_STEREO)
                .build())
            .setTransferMode(AudioTrack.MODE_STREAM)
            .setBufferSizeInBytes(frames * 4);
        if (lowLatency) {
            b.setPerformanceMode(AudioTrack.PERFORMANCE_MODE_LOW_LATENCY);
        }
        AudioTrack t = b.build();
        if (t.getState() != AudioTrack.STATE_INITIALIZED) {
            t.release();
            throw new IllegalStateException("the track did not initialize");
        }
        return t;
    }

    // played is the playback head, carried past the 32-bit wrap (Level.head).
    long played() {
        long now = System.nanoTime();
        long elapsed = headReadAt == 0 ? 0 : (now - headReadAt) * RATE / 1_000_000_000L;
        headReadAt = now;
        return level.head(track.getPlaybackHeadPosition(), written, elapsed);
    }

    // write never waits: what the track has no room for is dropped and counted.
    void write(short[] a, int frames) throws OutputLost {
        int w = track.write(a, 0, frames * 2, AudioTrack.WRITE_NON_BLOCKING);
        if (w < 0) {
            throw new OutputLost("the audio output stopped taking sound (" + w + ")");
        }
        written += w / 2;
        full += frames - w / 2;
    }

    // statsLoop prints a line at once, which tells the daemon that the track
    // is open, then one every statsMs.
    void statsLoop() {
        long next = System.nanoTime() - statsMs * 1_000_000L;
        while (true) {
            next += statsMs * 1_000_000L;
            long wait = next - System.nanoTime();
            if (wait > 0) {
                try {
                    Thread.sleep(wait / 1_000_000);
                } catch (InterruptedException e) {
                    return;
                }
            } else {
                next = System.nanoTime();
            }
            String line;
            synchronized (this) {
                if (track.getState() != AudioTrack.STATE_INITIALIZED) {
                    return;
                }
                line = statsLine();
            }
            System.out.println(line);
            System.out.flush();
        }
    }

    static String ms(double frames) {
        return String.format(Locale.ROOT, "%.1f", Level.ms(frames));
    }

    // delay is the time from now until the last frame written is heard, from
    // the track's timestamp; -1 when the track has none yet.
    String delay() {
        try {
            if (!track.getTimestamp(stamp)) {
                return "-1";
            }
        } catch (RuntimeException e) {
            return "-1";
        }
        double pending = written - stamp.framePosition - (System.nanoTime() - stamp.nanoTime) * (double) RATE / 1e9;
        return ms(pending);
    }

    // latency is what the hidden AudioTrack.getLatency() reports, in ms.
    String latency() {
        if (latencyMethod == null) {
            return "-1";
        }
        try {
            return String.valueOf(latencyMethod.invoke(track));
        } catch (ReflectiveOperationException | RuntimeException e) {
            return "-1";
        }
    }

    String statsLine() {
        played();
        return "path=" + (fast ? "fast" : "normal")
            + " level_ms=" + ms(level.smoothed())
            + " low_point_ms=" + (level.lowPoint() < 0 ? "-1" : ms(level.lowPoint()))
            + " target_ms=" + ms(level.cushion)
            + " step_ms=" + ms(level.step)
            + " buffer_ms=" + ms(capacity)
            + " delay_ms=" + delay()
            + " latency_ms=" + latency()
            + " underruns=" + track.getUnderrunCount()
            + " padded_ms=" + ms(level.paddedFrames)
            + " dropped_ms=" + ms(level.droppedFrames + full)
            + " fine=" + (level.longer + level.shorter)
            + " coarse=" + (level.pads + level.drops)
            + " raises=" + level.raises
            + " frames=" + played();
    }
}
