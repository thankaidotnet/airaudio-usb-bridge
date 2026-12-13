import java.util.Arrays;

// The level rule of the phone player: it keeps the sound waiting in the
// AudioTrack just large enough, which sets the player's delay and absorbs
// the difference between the USB host's clock and the phone speaker's clock.
// No android.* imports: it runs and is tested on any Java (LevelTest).
//
// The level is the frames written to the track minus the frames it has
// played, measured just before each 5 ms block is written. Android moves the
// playback head a mixer period at a time (4 ms on the fast path, 20 or 40 ms
// on ordinary outputs), so the level is a sawtooth as tall as that step. The
// rule therefore works on the low point of the sawtooth, the minimum over the
// measurements of the last two and a half steps of time (at least 40 ms), or,
// when the input comes in lumps, of ten of its longest recent gaps (at most a
// second); a burst of blocks that arrive together cannot fill it. It keeps
// the low point at a cushion:
//   - It learns the step from the head's advances, whatever the spacing of
//     the measurements: the smallest advance that recurs (within 16 frames)
//     is one step or several, so the step is the largest of it, its half,
//     its third and so on that explains nine in ten of the advances of the
//     last two seconds as whole multiples, within a twentieth or 16 frames
//     (outside underruns and head glitches; advances under 1 ms are reading
//     noise). Input that comes in lumps measures the head only now and then,
//     and an advance is then several steps; a frame of noise in the readings
//     cannot pull the step down.
//   - Coarse pad, only for starvation: at the start, after a pause of the
//     input (150 ms or more), after Android counted an underrun, or after a
//     gap in the input that left less than one step in the track and the
//     pipe. Silence fills the track up to the cushion and one step, less what
//     already waits in the input pipe. An underrun in steady play, or such a
//     gap, raises the cushion by 5 ms, up to a cap. It comes down 5 ms at a
//     time, to where it started: the first time only after 20 minutes
//     without an underrun or a gap of the input (also one it rode out: a
//     loss that recurs every few minutes would otherwise find it lowered
//     each time), then every three minutes.
//   - Trim, at most once per pad: a pad is sized before the output has
//     started to pull, and blocks keep arriving while it starts (32 to 118 ms
//     on the test phone), so the low point first lands well above the
//     cushion (80 ms on the test phone). The blocks queue: they are the
//     first sound after silence. An output can wake in two steps (a first
//     pull, then another wait), so the trim waits for the third pull after
//     the pad and one window of the low point after it, then drops the
//     excess above the cushion and the band, but at most one step of it.
//   - Run-off: the rest of a start's pile-up goes by playing 1 % faster
//     (blocks of 237 or 238 frames, 2.4 fewer on average) until the low
//     point is back at the cushion: nothing cut, up to about 15 s. Only
//     what lies more than CATCH_LINE (120 ms) above the cushion and the band
//     is dropped, once, at once.
//   - Coarse drop otherwise, once the low point had come back to the
//     cushion since the last pad, down to the cushion and the band, at most
//     one a second: when the low point has stayed more than a step (at least
//     10 ms, and with input in lumps a quarter of its longest gap) above the
//     cushion for half a second, as when input in lumps keeps it there; or
//     at once when it jumps more than 40 ms (or two steps) above. The half
//     second starts again only once the low point has fallen to half that
//     distance (hysteresis). An underrun therefore never turns into a quick
//     loop of pads and drops.
//   - Overflow: sound that would fill the track (what waits in the pipe
//     counted) is dropped from the input down to the cushion and a step, as
//     one coarse drop, instead of being refused by a full track in pieces;
//     before the output has pulled after a pad (a track that starts only
//     when full, before Android 12), the whole excess, from the blocks to
//     come too.
//   - Every coarse drop crossfades over FADE (5 ms) from what followed the
//     last frame written to what comes after the cut, so that it makes no
//     click.
//   - Fine: when the smoothed low point is a little off, one block of 240
//     frames goes out as 241 or 239, by linear interpolation that carries on
//     from the block before, so that the step makes no click.
final class Level {
    static final int RATE = 48000;
    static final int BLOCK = 240; // frames in one 5 ms block
    static final int HISTORY = 400; // blocks of measurements kept: 2 s
    static final double BUFFER_MS = 300; // the track's buffer unless given: a slow wake's pile-up, or lumps of 100 ms, on top of the largest cushion and step
    static final double BUFFER_OLD_MS = 100; // before Android 12, where every start fills the whole buffer
    static final int PAUSE = RATE * 150 / 1000; // input stopped this long: a pause, not a stall
    static final int STALL = RATE * 3; // the head stands still this long while a pull's worth waits: the output is lost
    static final int PERSIST = RATE / 2; // a low point more than a step above for this long is dropped
    static final int DROP_GAP = RATE;    // drops are at least this far apart
    static final long DECAY = RATE * 180L;          // after the first lowering, this long without an underrun lowers it again
    static final long DECAY_FIRST = RATE * 1200L;   // the first lowering after a raise waits this long
    static final int CATCH_LINE = RATE * 120 / 1000; // a start's pile-up beyond this is dropped; the rest runs off at 1 % (12 s for all of it)
    static final int CATCH_PER_5_BLOCKS = 12;         // the frames the run-off takes per five blocks: 1 %
    static final int FADE = BLOCK;                    // a coarse drop crossfades over 5 ms

    // Settings, in frames.
    int cushion;            // the low point kept; raised after underruns, lowered after quiet minutes
    final int cushionStart; // where it starts and comes back to
    final int cushionMax;   // the most it is raised to
    final int raise;        // what one underrun adds
    final int band;         // the smoothed low point this far off takes fine steps
    final int highGiven;    // a low point this far above the cushion is dropped; 0: max(40 ms, two steps)
    final int capacity;     // the track's buffer
    final int threshold;    // what the track needs before it starts: its start threshold, or its whole buffer
    final boolean fullStart; // the track starts only when full (before Android 12)
    final int fineGap = 10; // blocks between two fine steps
    final double alpha = 0.01; // weight of each new low point in the smoothed one

    int step;               // the head's step as learned, or the path's usual one until then

    private double smooth = -1, smoothLow;
    private boolean started, primed, settled, recovered;
    private boolean trimPending, moved; // a pad waits for its trim; the output has pulled since
    private int pulls;                  // head moves since the pad, up to the third
    private boolean glitch;             // the head was re-anchored since the last block
    private long lastUnderruns = -1;
    private long since, debt, filled, blocks;
    private long clock, restartAt;      // time in frames, from the gaps
    private long highSince = -1, lastDrop = Long.MIN_VALUE / 2, quietSince, lastPad;
    private final int[] lows = new int[HISTORY];      // levels since the last coarse correction
    private final long[] lowsAt = new long[HISTORY];  // and when they were measured
    private final int[] advances = new int[HISTORY];  // head advances, -1 when not usable
    private final int[] gaps = new int[HISTORY];      // gaps of the input, pauses left out
    private int inputGap;                             // the longest of them
    private final int[] scratch = new int[HISTORY];
    private int advanceAt, lastLevel;
    private long head, lastRaw, lastMove, absHead, oddElapsed;
    private int odd; // odd head readings in a row
    // The check of a step back of the counter (head): the head's own clock,
    // the readings with their times, and the check that is armed.
    static final int READS = 256;
    private final long[] readAt = new long[READS], readAbs = new long[READS];
    private final long[] ra = new long[2 * READS]; // the readings of the two windows
    private final int[] phases = new int[READS];
    private long hClock, reads, readsFrom, armedRead, postFrom, postAt, runSince, lastRawMove;
    private long armedAt = -1, underrunBefore = Long.MIN_VALUE / 2, underrunAfter = Long.MIN_VALUE / 2;
    private boolean headRead, learned; // the head was read once; the step was learned once
    private boolean unsure;            // a re-anchored head waits for its check
    private boolean loweredSinceRaise; // the cushion has come down once since it was last raised
    private long startDiscard;         // sound a start has discarded so far (dropped before the first pull, trimmed)
    private final int[] last = new int[2]; // the last frame written, left and right
    private final short[] fadeFrom = new short[2 * FADE]; // what followed the last frame written when a drop began
    private final short[] fadeNext2 = new short[2 * FADE]; // the same while a crossfade still ran
    private int fadeLen, fadeAt;       // frames of it, and how many the crossfade has taken
    private boolean fadeNext;          // render saves them from the next block
    private int catchAcc;              // fifths of a frame of the run-off

    // Counters, in frames and events.
    long paddedFrames, droppedFrames, longer, shorter, pads, drops, raises, lowers, glitches;
    long shifts;    // steps back (or ahead) of the counter found and made good
    long trims;     // the drops that trimmed a pad's excess
    long overflows; // the drops of sound that would have filled the track
    long startDiscardMost; // the most sound one start discarded
    long caughtUp;  // frames the run-off of starts took out (1 % faster, nothing cut)

    // The plan for one block, set by next().
    int pad;  // frames of silence to write before the block
    int skip; // frames dropped from the start of the block
    int out;  // frames to write from the rest: as many, or one more or less

    Level(int cushion, int cushionMax, int raise, int band, int highGiven, int capacity, int threshold, boolean fullStart, int step) {
        this.cushion = cushion;
        this.cushionStart = cushion;
        this.cushionMax = cushionMax;
        this.raise = raise;
        this.band = band;
        this.highGiven = highGiven;
        this.capacity = capacity;
        this.threshold = threshold;
        this.fullStart = fullStart;
        this.step = step;
        Arrays.fill(advances, -1);
    }

    /** Settings in milliseconds; 0 or less takes the default for the path. */
    static final class Settings {
        double cushionMs, cushionMaxMs, highMs, bandMs;
    }

    // Defaults per path: cushion, band, and the step assumed until the head's
    // step is learned: the fast mixer's 4 ms, and on ordinary outputs the
    // largest seen, 40 ms, so that the first pull finds enough whatever the
    // output (a smaller step learned then leaves the level high, and the trim
    // takes it down).
    static final double[] FAST = {6, 1, 4};
    static final double[] NORMAL = {10, 2, 40};
    static final double CUSHION_MAX = 40, RAISE = 5;

    static int frames(double ms) {
        return (int) Math.round(ms * RATE / 1000);
    }

    static double ms(double frames) {
        return frames * 1000 / RATE;
    }

    private static double pick(double given, double fallback) {
        return given > 0 ? given : fallback;
    }

    /** The start threshold to ask for: the cushion and the path's usual step. */
    static int startFor(boolean fast, Settings s) {
        double[] d = fast ? FAST : NORMAL;
        return frames(pick(s.cushionMs, d[0]) + d[2]);
    }

    /**
     * The rule for a track of capacity frames. threshold is the start
     * threshold Android set, or 0 where the track starts only when its buffer
     * is full (before Android 12).
     */
    static Level make(boolean fast, Settings s, int capacity, int threshold) {
        double[] d = fast ? FAST : NORMAL;
        int step = frames(d[2]);
        // The cushion, a step and two blocks fit the buffer.
        int room = Math.max(2, capacity - step - 2 * BLOCK);
        int max = Math.max(1, Math.min(frames(pick(s.cushionMaxMs, CUSHION_MAX)), room));
        int cushion = Math.max(1, Math.min(frames(pick(s.cushionMs, d[0])), max));
        int band = Math.max(1, frames(pick(s.bandMs, d[1])));
        int high = s.highMs > 0 ? Math.max(1, frames(s.highMs)) : 0;
        boolean full = threshold <= 0;
        return new Level(cushion, max, frames(RAISE), band, high, capacity, full ? capacity : threshold, full, step);
    }

    long head(int raw, long written) {
        return head(raw, written, 0);
    }

    /**
     * The track's 32-bit playback head as a count that never wraps and never
     * goes back. The raw reading is followed as it is, unwrapped; the head is
     * the largest reading seen, so a reading a little behind (noise, or the
     * real head after a blip ahead) is no move and heals by itself once the
     * real head passes it, losing nothing. A reading past what was written,
     * or back by more than the buffer, cannot be real: one or two such
     * readings are ignored; from the third in a row on (the counter really
     * jumped, as when Android restarts a track) the head is re-anchored at its
     * own last value plus the time since the last good reading (elapsed adds
     * up the time since each reading, in frames), no more than what was
     * written. A reading back by more than a step (at least 10 ms) is taken
     * as the counter's own step back at once, the same way, so that the head
     * does not stand still while the counter catches up. Such intervals are
     * not used to learn the step.
     *
     * The counter can also step back for good by less than that, or step
     * back with the head's own move, so that it only shows as an advance that
     * is no whole number of steps; and a re-anchored head is off by up to a
     * step. Each of these (a reading back by more than a frame of noise, an
     * advance that is no whole number of steps, a re-anchor) is checked a
     * window later (watch(): eight steps, 80 to 320 ms): in steady running
     * the readings keep pace with the time, so the readings of the window
     * before it and of the window after it, less their times, have the same
     * mean, but for what the counter stepped back. That difference is made
     * good: exactly, where the head moves a whole number of steps (the
     * position of the readings within a step tells the part of a step, the
     * means the whole steps); otherwise when it is more than half a step. A
     * blip ahead then shows no difference, and a head re-anchored too far is
     * set back, held where it is until the real head passes it. Underruns, a
     * head that stood still, or too few readings leave it unchecked.
     */
    long head(int raw, long written, long elapsed) {
        long e = Math.max(0, elapsed);
        hClock += e;
        long r = raw & 0xffffffffL;
        if (!headRead) { // the first reading: where the counter starts
            headRead = true;
            lastRaw = r;
            absHead = raw;
            head = Math.min(absHead, written);
        }
        long d = (r - lastRaw) & 0xffffffffL;
        if (d >= 1L << 31) {
            d -= 1L << 32; // the counter's step, signed
        }
        long abs = absHead + d;
        oddElapsed += e;
        boolean event = false;
        if (abs > written && armedAt >= 0 && abs - written <= step + frames(5)) {
            // A little past what was written while a check is armed: the
            // counter is followed from a step too far on (the re-anchor took
            // an edge that came late). Whole steps back, to what was written
            // or less; the check counts from here.
            abs -= (abs - written + step - 1) / step * step;
            postFrom = reads;
            postAt = hClock;
        } else if (abs > written || abs < head - capacity) {
            glitches++;
            glitch = true;
            if (++odd < 3) {
                return head;
            }
            abs = Math.max(head, Math.min(written, head + oddElapsed));
            event = unsure = true;
        } else if (d < -frames(1)) {
            // The reading went back by more than a frame of noise: the
            // counter's own step back, or the real head after a blip ahead.
            // The counter is followed from where the readings before it say
            // the head is now (expected), or else from the head and the time
            // since the last reading; the head stays where it is until the
            // counter passes it. The check settles the rest.
            glitches++;
            glitch = true;
            event = true;
            long at = expected(hClock);
            abs = Math.min(written, at >= 0 ? at : head + oddElapsed);
        } else if (d > 0 && learned && !whole(d)) {
            event = true;
        }
        if (abs > absHead) {
            if (hClock - lastRawMove > 2 * step + frames(10)) {
                runSince = hClock; // it stood still: steady running starts again
            }
            lastRawMove = hClock;
        }
        odd = 0;
        oddElapsed = 0;
        lastRaw = r;
        absHead = abs;
        head = Math.max(head, abs);
        readAt[(int) (reads % READS)] = hClock;
        readAbs[(int) (reads % READS)] = abs;
        reads++;
        if (event && armedAt < 0) {
            underrunBefore = Math.max(underrunBefore, underrunAfter);
            armedAt = postAt = hClock;
            armedRead = postFrom = reads - 1;
        }
        if (armedAt >= 0 && hClock - postAt >= watch()) { // a window after the event, or after the last step back to what was written
            settle(written);
            armedAt = -1;
        }
        return head;
    }

    /** The window of the check of a step back of the counter. */
    int watch() {
        return Math.min(frames(320), Math.max(frames(80), 8 * step));
    }

    // whole: an advance of a whole number of steps, within a twentieth or 16 frames.
    private boolean whole(long d) {
        long times = Math.round(d / (double) step);
        return times >= 1 && Math.abs(d - times * step) <= Math.max(16, step / 20);
    }

    // settle checks the readings around the one that armed the check (see
    // head) and makes good what the counter stepped back.
    private void settle(long written) {
        unsure = false;
        // The windows: no underrun inside (a head that waited, or took less
        // than a step, keeps no pace); the one after ends at the first.
        long from = Math.max(Math.max(armedAt - watch(), runSince), underrunBefore + 1);
        long until = underrunAfter >= armedAt ? underrunAfter : Long.MAX_VALUE;
        long first = Math.max(readsFrom, reads - READS);
        int pre = 0, post = 0;
        double preSum = 0, postSum = 0;
        long preAt0 = -1, preAt1 = 0, preAbs0 = 0, preAbs1 = 0, postAt0 = -1, postAt1 = 0, postAbs0 = 0, postAbs1 = 0;
        for (long i = first; i < reads; i++) {
            int k = (int) (i % READS);
            long at = readAt[k], abs = readAbs[k];
            if (i < armedRead) {
                if (at < from) {
                    continue;
                }
                if (preAt0 < 0) {
                    preAt0 = at;
                    preAbs0 = abs;
                }
                preAt1 = at;
                preAbs1 = abs;
                ra[pre] = abs;
                pre++;
                preSum += abs - at;
            } else if (at < until && i >= postFrom) {
                if (postAt0 < 0) {
                    postAt0 = at;
                    postAbs0 = abs;
                }
                postAt1 = at;
                postAbs1 = abs;
                ra[READS + post] = abs;
                post++;
                postSum += abs - at;
            }
        }
        if (!steady(pre, preAt0, preAt1, preAbs0, preAbs1) || !steady(post, postAt0, postAt1, postAbs0, postAbs1)) {
            return;
        }
        double lag = preSum / pre - postSum / post; // more than 0: the counter fell behind
        long shift = Math.abs(lag) > Math.max(frames(3), step / 2) ? Math.round(lag) : 0;
        // The step as learned, or a part of it while the guess is a multiple
        // of the real one (at the start).
        for (int k = 1; step / k >= frames(1); k++) {
            int q = step / k;
            int phasePre = phase(q, 0, pre), phasePost = phase(q, READS, post);
            if (phasePre >= 0 && phasePost >= 0) {
                long part = Math.floorMod(phasePre - phasePost, (long) q);
                shift = part + q * Math.round((lag - part) / q);
                break;
            }
        }
        if (shift == 0) {
            return;
        }
        absHead = Math.min(written, absHead + shift);
        head = Math.max(head, absHead);
        shifts++;
        glitch = true;
        readsFrom = reads; // the readings so far count from before the shift
    }

    // expected is where the head is at the head's time now, from the readings
    // of the window before it (steady, no underrun): their mean pace with
    // the time, on the grid of positions they share (a whole number of steps
    // apart); -1 when they tell nothing.
    private long expected(long now) {
        long from = Math.max(Math.max(now - watch(), runSince), Math.max(underrunBefore, underrunAfter) + 1);
        int n = 0;
        double sum = 0;
        long at0 = -1, at1 = 0, abs0 = 0, abs1 = 0;
        for (long i = Math.max(readsFrom, reads - READS); i < reads; i++) {
            int k = (int) (i % READS);
            if (readAt[k] < from) {
                continue;
            }
            if (at0 < 0) {
                at0 = readAt[k];
                abs0 = readAbs[k];
            }
            at1 = readAt[k];
            abs1 = readAbs[k];
            ra[n++] = readAbs[k];
            sum += readAbs[k] - readAt[k];
        }
        if (!steady(n, at0, at1, abs0, abs1)) {
            return -1;
        }
        double mid = now + sum / n; // the middle of the sawtooth of the head against the time
        for (int k = 1; step / k >= frames(1); k++) {
            int q = step / k;
            int p = phase(q, 0, n);
            if (p >= 0) {
                return p + q * (long) Math.ceil((mid - q / 2.0 - p) / q);
            }
        }
        return Math.round(mid);
    }

    // steady: at least four readings over at least a step, and the head kept
    // pace with the time between the first and the last, within a step and 5 ms.
    private boolean steady(int n, long at0, long at1, long abs0, long abs1) {
        return n >= 4 && at1 - at0 >= step && abs1 - abs0 >= at1 - at0 - step - frames(5);
    }

    // phase is the position within a step of q frames that at least three in
    // four of the n readings at ra[from..] share (within 2 frames), or -1.
    private int phase(int q, int from, int n) {
        for (int i = 0; i < n; i++) {
            phases[i] = (int) Math.floorMod(ra[from + i], (long) q);
        }
        Arrays.sort(phases, 0, n);
        int mode = phases[0], most = 0;
        for (int i = 0; i < n; ) {
            int j = i;
            while (j < n && phases[j] == phases[i]) {
                j++;
            }
            if (j - i > most) {
                most = j - i;
                mode = phases[i];
            }
            i = j;
        }
        int near = 0;
        for (int i = 0; i < n; i++) {
            long dist = Math.floorMod(phases[i] - mode, (long) q);
            if (Math.min(dist, q - dist) <= 2) {
                near++;
            }
        }
        return near * 4 >= n * 3 ? mode : -1;
    }

    /**
     * The head has not moved for STALL while at least a pull's worth waited
     * in the track. A rest smaller than a step that the output leaves and
     * waits on does not count, and so after a pause of the input (the track
     * has run down to such a rest, or to nothing) the count starts again.
     */
    boolean stalled() {
        return clock - lastMove >= STALL;
    }

    double smoothed() {
        return Math.max(0, smooth);
    }

    double lowPoint() {
        return primed ? smoothLow : -1;
    }

    /** The rest of a coarse drop still to come out of the input. */
    long debtLeft() {
        return debt;
    }

    /** The low point far enough above the cushion to be dropped. */
    int high() {
        return highGiven > 0 ? highGiven : Math.max(frames(40), 2 * step);
    }

    /** The level a coarse pad fills to; never more than the buffer less a block. */
    int fill(boolean restart) {
        int f = cushion + step;
        // A track that has to start again needs its threshold; one that
        // starts only when full needs its whole buffer.
        if (restart || !fullStart) {
            f = Math.max(f, threshold - BLOCK);
        }
        return Math.min(f, capacity - BLOCK);
    }

    /**
     * The window of the low point, in frames of time: two and a half steps,
     * at least 40 ms; when the input comes in lumps (a gap longer than a step
     * and a block in the last two seconds), ten of the longest gaps, so that
     * it holds enough lumps to see how far the longer gaps drain the track;
     * at most a second.
     */
    int window() {
        int w = Math.max(frames(40), step * 5 / 2);
        if (inputGap > step + BLOCK) {
            w = Math.max(w, inputGap * 10);
        }
        return Math.min(RATE, w);
    }

    private static int gcd(int a, int b) {
        while (b != 0) {
            int t = a % b;
            a = b;
            b = t;
        }
        return a;
    }

    // learn finds the step: the smallest advance that recurs (within 16
    // frames) is one step or several (input in lumps measures the head only
    // every few steps), so the step is the largest of it, its half, its
    // third, and so on down to 1 ms, that explains nine in ten advances as
    // whole multiples (within a twentieth or 16 frames).
    private void learn() {
        int n = 0;
        for (int a : advances) {
            if (a >= frames(1)) {
                scratch[n++] = a;
            }
        }
        if (n < 4) {
            return;
        }
        Arrays.sort(scratch, 0, n);
        int least = -1;
        for (int i = 0; i < n && least < 0; ) {
            int j = i;
            while (j < n && scratch[j] - scratch[i] <= 16) {
                j++;
            }
            if (j - i >= 2 || n < 8) {
                least = scratch[(i + j - 1) / 2];
            }
            i = j;
        }
        if (least < 0) {
            return;
        }
        for (int k = 1; least / k >= frames(1); k++) {
            int q = Math.round(least / (float) k);
            if (explains(q, n)) {
                step = q;
                learned = true;
                return;
            }
        }
    }

    private boolean explains(int q, int n) {
        int tolerance = Math.max(16, q / 20), ok = 0;
        for (int k = 0; k < n; k++) {
            int times = Math.round(scratch[k] / (float) q);
            if (times >= 1 && Math.abs(scratch[k] - times * q) <= tolerance) {
                ok++;
            }
        }
        return ok * 10 >= n * 9;
    }

    private void longestGap() {
        int most = 0;
        for (int g : gaps) {
            most = Math.max(most, g);
        }
        inputGap = most;
    }

    private void restartWindow() {
        filled = 0;
        restartAt = clock;
        settled = false;
    }

    // drop plans a coarse drop of frames from the input, this block first;
    // render crossfades over it.
    private void drop(long frames, int m) {
        fadeNext = true;
        skip = (int) Math.min(frames, m);
        debt = frames - skip;
        droppedFrames += skip;
        drops++;
        out = m - skip;
        since = 0;
        lastDrop = clock;
        highSince = -1;
        restartWindow();
    }

    /**
     * Plans the next block of m frames. level: frames written minus frames
     * played, measured just before it; pending: frames already waiting in the
     * input pipe; advance: how far the head moved since the last measurement;
     * gap: the time since the last block, in frames; underruns: Android's
     * underrun count.
     */
    void next(int level, int pending, int advance, int gap, long underruns, int m) {
        pad = 0;
        skip = 0;
        out = m;
        since++;
        blocks++;
        clock += gap;
        lastLevel = level;
        boolean pause = gap >= PAUSE;
        if (advance > 0 || level < step) {
            lastMove = clock;
        }
        boolean underrun = lastUnderruns >= 0 && underruns > lastUnderruns;
        lastUnderruns = underruns;
        if (underrun) { // on the head's own clock: no check of a step back across it
            if (armedAt < 0 || hClock < armedAt) {
                underrunBefore = hClock;
            } else if (underrunAfter < armedAt) {
                underrunAfter = hClock;
            }
        }
        advances[advanceAt] = started && !underrun && !glitch ? advance : -1;
        gaps[advanceAt] = pause ? 0 : gap;
        advanceAt = (advanceAt + 1) % HISTORY;
        glitch = false;
        if (blocks % 4 == 0) {
            learn();
            longestGap();
        }
        smooth = smooth < 0 ? level : smooth + alpha * (level - smooth);
        if (pause) {
            debt = 0; // a drop from before the pause does not take the new sound
        }
        if (debt > 0) { // the rest of a coarse drop
            skip = (int) Math.min(debt, m);
            debt -= skip;
            droppedFrames += skip;
            out = m - skip;
            if (debt == 0) {
                restartWindow(); // the low point counts from when the drop is done
            }
            return;
        }
        // A gap of the input longer than the starting cushion (and a block)
        // that the cushion rode out counts too: the loss is still there, and
        // the cushion is what holds it.
        if (gap > BLOCK + cushionStart && !pause) {
            quietSince = clock;
        }
        if (cushion > cushionStart && clock - quietSince >= (loweredSinceRaise ? DECAY : DECAY_FIRST)) {
            cushion = Math.max(cushionStart, cushion - raise);
            lowers++;
            loweredSinceRaise = true;
            quietSince = clock;
        }
        int have = level + pending;
        boolean gapShort = gap > step + BLOCK && have < step;
        if (!started || underrun || pause || gapShort) {
            // Starving in steady play, from an underrun or from a gap of the
            // input: the cushion is too small for this output or this input.
            // Not within a window of a pad: the pad's own start does not count.
            if ((underrun || gapShort) && started && clock - lastPad >= window() && !pause) {
                quietSince = clock;
                loweredSinceRaise = false;
                if (cushion < cushionMax) {
                    cushion = Math.min(cushionMax, cushion + raise);
                    raises++;
                }
            }
            int fill = fill(!started || pause);
            if (!started) {
                quietSince = clock;
            }
            started = true;
            if (have < fill) {
                pad = fill - have;
                paddedFrames += pad;
                pads++;
                lastPad = clock;
                since = 0;
                last[0] = 0;
                last[1] = 0;
                fadeNext = false; // after silence the sound starts as it is
                fadeLen = fadeAt = 0;
                restartWindow();
                recovered = false;
                trimPending = true;
                moved = false;
                pulls = 0;
                startDiscard = 0;
                highSince = -1;
                return;
            }
        }
        if (have + m > capacity - BLOCK) {
            long excess = have + m - (cushion + step + m);
            if (excess > 0) {
                // In steady play from the input there is; before the output
                // pulls after a pad (a track that starts only when its buffer
                // is full, before Android 12), the whole excess as one drop,
                // also from the blocks still to come.
                overflows++;
                drop(trimPending && !moved ? excess : Math.min(excess, pending + m), m);
                return;
            }
        }
        if (advance > 0) {
            moved = true; // the output has pulled since the pad
        }
        // From a re-anchor of the head until its check, the head may be off
        // by up to a step: the low point is not measured and nothing is
        // corrected (0.5.5 took fine steps on such levels, which stayed in the
        // track: it settled 2.6 ms low after a counter reset on the 40 ms
        // path in the fifth check's simulation). A step back is re-anchored
        // from the readings' own pace, close enough to go on.
        if (unsure) {
            return;
        }
        if (trimPending && advance > 0 && pulls < 3 && ++pulls == 3) {
            restartWindow(); // the trim's low point counts from the third pull
        }
        lows[(int) (filled % HISTORY)] = level;
        lowsAt[(int) (filled % HISTORY)] = clock;
        filled++;
        int w = window();
        if (clock - restartAt < w) {
            return; // settling after a coarse correction
        }
        int low = Integer.MAX_VALUE;
        for (long i = 1; i <= Math.min(filled, HISTORY); i++) {
            int at = (int) ((filled - i) % HISTORY);
            if (clock - lowsAt[at] > w) {
                break;
            }
            low = Math.min(low, lows[at]);
        }
        if (trimPending && pulls < 3) {
            return; // the output may still be waking up
        }
        if (trimPending) {
            trimPending = false;
            // Down to the cushion and the band, within what is left of the
            // step a start may discard; less than half a block is left to
            // the fine steps, more than a step to the run-off.
            int excess = (int) Math.min(low - cushion - band, step - startDiscard);
            if (excess > BLOCK / 2) {
                trims++;
                startDiscard += excess;
                startDiscardMost = Math.max(startDiscardMost, startDiscard);
                drop(excess, m);
                return;
            }
        }
        if (!settled) {
            settled = true;
            primed = true;
            smoothLow = low;
        } else {
            smoothLow += alpha * (low - smoothLow);
        }
        if (Math.abs(smoothLow - cushion) <= band) {
            recovered = true;
        }
        // A low point more than a step above (at least 10 ms; with input in
        // lumps also more than a quarter of its longest gap, as the low point
        // of a second moves that much with the gaps it happens to hold) for
        // half a second, or more than the drop line once it had come back to
        // the cushion, is dropped. After a pad, until the low point is back,
        // the start's pile-up runs off at 1 % instead (below), and only what
        // lies more than CATCH_LINE above is dropped, at once.
        int above = Math.max(Math.max(step, frames(10)), inputGap / 4);
        if (low > cushion + above) {
            if (highSince < 0) {
                highSince = clock;
            }
        } else if (low <= cushion + above / 2) {
            highSince = -1;
        }
        if (!recovered) {
            int beyond = low - cushion - band - CATCH_LINE;
            if (beyond > BLOCK / 2 && clock - lastDrop >= DROP_GAP) {
                drop(beyond, m);
                return;
            }
        } else if ((highSince >= 0 && clock - highSince >= PERSIST || low > cushion + high()) && clock - lastDrop >= DROP_GAP) {
            drop(low - cushion - band, m);
            return;
        }
        // The start's pile-up: 2.4 frames fewer per block (1 %, 17 cents),
        // until the smoothed low point is within two bands.
        if (!recovered && smoothLow > cushion + 2 * band && m == BLOCK) {
            catchAcc += CATCH_PER_5_BLOCKS;
            int k = catchAcc / 5;
            catchAcc -= 5 * k;
            out = m - k;
            smoothLow -= k;
            caughtUp += k;
            shorter++;
            since = 0;
            return;
        }
        // Well off the cushion a step comes with every block: 200 frames a
        // second, a speed change of 0.4 %.
        double off = Math.abs(smoothLow - cushion);
        int every = off > 2 * band ? 1 : fineGap;
        if (since >= every && m == BLOCK) {
            if (smoothLow > cushion + band) {
                out = m - 1;
                smoothLow -= 1; // the next measurements carry the step
                shorter++;
                since = 0;
            } else if (smoothLow < cushion - band) {
                out = m + 1;
                smoothLow += 1;
                longer++;
                since = 0;
            }
        }
    }

    /**
     * Writes the planned block into dst, interleaved left and right: src's m
     * frames less the skipped ones, as out frames. Output frame j sits at input
     * position (j + 1) * k / n - 1 of the k frames kept, so the last output
     * frame is the last input frame and the frame before the block is position
     * -1: the sampling carries on across block edges without a step. With
     * n == k the frames pass unchanged, bit for bit. After a coarse drop the
     * first FADE frames written crossfade from the frames that followed the
     * last one written before it (saved when the drop began) to the frames
     * after it, so that the cut makes no click; when the block where the drop
     * ends has fewer frames left, the crossfade carries on in the next ones
     * (0.5.5 stopped it there: a drop that left one frame jumped by most of
     * the step it was to hide). A drop that begins while a crossfade still
     * runs (drops in blocks back to back, as overflows can be) fades from that
     * crossfade carried on (0.5.6 started again from the bare frames: a step
     * of 9459). Returns out.
     */
    int render(short[] src, int m, short[] dst) {
        int k = m - skip, n = out, base = 2 * skip;
        if (fadeNext) { // a drop begins with this block: what followed the last frame written
            fadeNext = false;
            int len = Math.min(FADE, m);
            if (fadeAt < fadeLen) {
                // A crossfade is still running (a drop in the block before):
                // what followed is that crossfade carried on, from where it is.
                for (int j = 0; j < len; j++) {
                    int at = fadeAt + j;
                    for (int c = 0; c < 2; c++) {
                        int b = src[2 * j + c];
                        fadeNext2[2 * j + c] = at < fadeLen ? (short) Math.floorDiv(fadeFrom[2 * at + c] * (fadeLen - at) + b * (at + 1) + (fadeLen + 1) / 2, fadeLen + 1) : (short) b;
                    }
                }
                System.arraycopy(fadeNext2, 0, fadeFrom, 0, 2 * len);
            } else {
                System.arraycopy(src, 0, fadeFrom, 0, 2 * len);
            }
            fadeLen = len;
            fadeAt = 0;
        }
        if (k <= 0) {
            return 0;
        }
        if (n == k) {
            System.arraycopy(src, base, dst, 0, 2 * k);
        } else {
            for (int j = 0; j < n; j++) {
                int num = (j + 1) * k - n;
                int i = Math.floorDiv(num, n);
                int frac = num - i * n;
                for (int c = 0; c < 2; c++) {
                    int a = i < 0 ? last[c] : src[base + 2 * i + c];
                    int b = frac == 0 ? a : src[base + 2 * (i + 1) + c];
                    dst[2 * j + c] = (short) Math.floorDiv(a * (n - frac) + b * frac + n / 2, n);
                }
            }
        }
        if (fadeAt < fadeLen) { // the crossfade, carried on into the next block when this one ends first
            int len = Math.min(fadeLen - fadeAt, n);
            for (int j = 0; j < len; j++) {
                int at = fadeAt + j;
                for (int c = 0; c < 2; c++) {
                    dst[2 * j + c] = (short) Math.floorDiv(fadeFrom[2 * at + c] * (fadeLen - at) + dst[2 * j + c] * (at + 1) + (fadeLen + 1) / 2, fadeLen + 1);
                }
            }
            fadeAt += len;
        }
        last[0] = src[base + 2 * (k - 1)];
        last[1] = src[base + 2 * (k - 1) + 1];
        return n;
    }
}
