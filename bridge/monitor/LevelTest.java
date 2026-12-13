import java.util.ArrayList;
import java.util.Collections;
import java.util.List;
import java.util.Random;

// Tests the level rule on a simulated track, with plain Java on any computer:
//   javac -d out Level.java LevelTest.java && java -cp out LevelTest
// The Go suite runs it (TestPlayerLevelRule) when it finds a JDK. Exit status
// 0 when every check holds.
final class LevelTest {
    static int failures, before;

    static void check(boolean ok, String what) {
        if (!ok) {
            failures++;
            System.out.println("FAIL " + what);
        }
    }

    static void done(String name) {
        if (failures == before) {
            System.out.println("ok   " + name);
        }
        before = failures;
    }

    // The three outputs seen on the test phone: the fast mixer (the head
    // moves 192 frames every 4 ms), the ordinary mixer of the primary output
    // (960 frames, 15.9 to 24.2 ms apart, 20 ms on average) and the deep
    // buffer output (1920 frames every 40.0 ms).
    static final class Path {
        final String name;
        final boolean fast;
        final int step;
        final double jitterMs;

        Path(String name, boolean fast, int step, double jitterMs) {
            this.name = name;
            this.fast = fast;
            this.step = step;
            this.jitterMs = jitterMs;
        }
    }

    static final Path FAST = new Path("fast path (4 ms steps)", true, 192, 0.5);
    static final Path PRIMARY = new Path("ordinary path (20 ms steps)", false, 960, 4.1);
    static final Path DEEP = new Path("deep buffer (40 ms steps)", false, 1920, 0.2);
    static final Path[] PATHS = {FAST, PRIMARY, DEEP};

    // The track's side, on the speaker's clock: once the frames written reach
    // the start threshold, the output takes 30 to 120 ms to start pulling (on
    // the test phone Android reports 32 to 118 ms), then the head takes a
    // step at each mixer period, with jitter around the period's grid. A pull that finds
    // less than a step takes what is there and counts an underrun; after 50
    // empty pulls Android stops the track, and it starts again only at the
    // threshold.
    static final class Track {
        final Path p;
        final int threshold, capacity;
        final Random r;
        final double period;
        // Model B (the second check's): a pull that finds less than a step
        // waits for a whole step instead of taking what is there; the rest
        // stays in the track, and the track is never stopped.
        final boolean waitFull;
        long written, played, underruns, refused;
        boolean started;
        int empty, k;
        double base, next;
        // Two-step wake: after its first pull the output waits another 40 to
        // 120 ms before it really runs (seen on the test phone when sound
        // comes back after standby).
        final boolean twoStep = TWO_STEP;

        Track(Path p, int threshold, int capacity, boolean waitFull, Random r) {
            this.p = p;
            this.threshold = threshold;
            this.capacity = capacity;
            this.waitFull = waitFull;
            this.r = r;
            this.period = p.step / (double) Level.RATE;
        }

        void schedule() {
            next = base + k * period + (r.nextDouble() * 2 - 1) * p.jitterMs / 1000;
        }

        void until(double now) {
            while (started && next <= now) {
                long have = written - played;
                if (have < p.step) {
                    underruns++;
                    if (!waitFull) {
                        played = written;
                        empty = have == 0 ? empty + 1 : 0;
                        if (empty >= 50) {
                            started = false;
                        }
                    }
                } else {
                    played += p.step;
                    empty = 0;
                }
                k++;
                if (twoStep && k == 1) {
                    base += WAKE_WAIT >= 0 ? WAKE_WAIT : 0.040 + r.nextDouble() * 0.080;
                }
                schedule();
            }
        }

        // wrote writes n frames, or what fits: a full track refuses the rest.
        void wrote(int n, double now) {
            long fits = Math.max(0, Math.min(n, capacity - (written - played)));
            refused += n - fits;
            written += fits;
            if (!started && written - played >= threshold) {
                started = true;
                empty = 0;
                k = 0;
                base = now + (START_DELAY >= 0 ? START_DELAY : 0.030 + r.nextDouble() * 0.090);
                schedule();
            }
        }
    }

    // When the input's blocks arrive: every 5 ms of the input's clock, which
    // runs ppm fast against the speaker's, with up to jitter ms of delay each;
    // less pauses (blocks lost); plus bursts (extra blocks at one moment) and
    // stalls (blocks held, then delivered together). late adds, once a minute
    // at a random moment, a stall of 15 to 27 ms, as the bridge reports them.
    static List<Double> arrivals(double seconds, double ppm, double jitterMs, long seed,
                                 double[][] pauses, double[][] bursts, double[][] stalls, boolean late) {
        Random r = new Random(seed + SEED);
        List<double[]> held = new ArrayList<>();
        for (double[] s : stalls) {
            held.add(s);
        }
        if (late) {
            for (int minute = 0; minute * 60 < seconds; minute++) {
                held.add(new double[] {minute * 60 + 10 + r.nextDouble() * 40, 0.015 + r.nextDouble() * 0.012});
            }
        }
        double step = Level.BLOCK / (Level.RATE * (1 + ppm * 1e-6));
        List<Double> times = new ArrayList<>();
        outer:
        for (int i = 0; i * step < seconds; i++) {
            double t = i * step + r.nextDouble() * jitterMs / 1000;
            for (double[] p : pauses) {
                if (t >= p[0] && t < p[0] + p[1]) {
                    continue outer;
                }
            }
            for (double[] s : held) {
                if (t >= s[0] && t < s[0] + s[1]) {
                    t = s[0] + s[1];
                }
            }
            times.add(t);
        }
        for (double[] b : bursts) {
            for (int k = 0; k < (int) b[1]; k++) {
                times.add(b[0]);
            }
        }
        Collections.sort(times);
        return times;
    }

    static final double[][] NONE = {};

    // Every run on ordinary paths uses Model B while this is set.
    static boolean MODEL_B;
    // Every (re)start wakes in two steps while this is set.
    static boolean TWO_STEP;
    // When set (seconds): the output's start delay, and the wait of a
    // two-step wake, instead of random ones.
    static double START_DELAY = -1, WAKE_WAIT = -1;
    // The track's buffer, and a track that starts only when it is full
    // (before Android 12), while this is set.
    static boolean OLD;
    // Settings for the runs, when not the defaults.
    static Level.Settings SETTINGS;
    // Head readings through Level.head with this much noise: one reading in
    // a hundred a frame off; and one blip of 333 frames ahead at BLIP_AT s.
    static boolean NOISE;
    static double BLIP_AT = -1;
    // The counter steps back by BACK frames for good at BACK_AT s (BACK < 0:
    // it starts again from 0).
    static double BACK_AT = -1;
    static long BACK;

    // Checks every run must pass: the rule never took the output for lost,
    // and a full track never refused sound after the warm-up.
    static String tag(Path p) {
        return (MODEL_B && !p.fast ? " (Model B)" : !p.fast ? " (Model A)" : "") + (TWO_STEP ? " (two-step wake)" : "");
    }

    static void common(Run r, String name) {
        check(!r.stalled, name + ": taken for a lost output");
        check(r.refusedLate == 0, name + ": a full track refused " + r.refusedLate + " frames");
        // The counter never stepped back here: the head is never moved for it.
        check(BACK_AT >= 0 || r.lv.shifts == 0 && Math.abs(r.headError) <= 1, name + ": " + r.lv.shifts + " shifts of the head, off by " + r.headError + " at the end");
    }

    // Input in lumps, as through adb over Wi-Fi: the blocks are made every
    // 5 ms (the average rate exact) but delivered together at irregular
    // moments 20 to 100 ms apart.
    static List<Double> lumps(double seconds, long seed) {
        Random r = new Random(seed + SEED);
        List<Double> times = new ArrayList<>();
        double step = Level.BLOCK / (double) Level.RATE, lump = 0.02 + r.nextDouble() * 0.08;
        for (int i = 0; i * step < seconds; i++) {
            double made = i * step;
            while (lump < made) {
                lump += 0.02 + r.nextDouble() * 0.08;
            }
            times.add(lump);
        }
        return times;
    }

    // -Dseed=N shifts every random seed, to try the rule on other draws.
    static final long SEED = Long.getLong("seed", 0);

    static final class Run {
        Level lv;
        Track track;
        int events; // late stalls in the input
        // After the warm-up and outside the quiet seconds after each event:
        double leastLow = Double.MAX_VALUE, mostLow = -Double.MAX_VALUE;
        long leastRaw = Long.MAX_VALUE;
        long longer0 = -1, shorter0 = -1;
        long cushionEnd;
        boolean stalled;    // the rule said the output was lost
        long refusedLate;   // frames a full track refused after the warm-up
        long headError, worstHeadError; // the head followed less the real one: at the end, and the most from a second after a step back
        double caughtUntil = -1; // the time of the start's last run-off step
        // A stats line every second from the first block on: its time, the
        // low point, the level (averaged over the last 200 ms, as the delay
        // follows it) and the underruns so far.
        final List<double[]> lines = new ArrayList<>();

        // drops since the stats line at t
        long dropsSince(double t) {
            return lv.drops - (long) lineAt(t)[4];
        }

        double[] lineAt(double t) {
            for (double[] l : lines) {
                if (l[0] >= t) {
                    return l;
                }
            }
            return lines.get(lines.size() - 1);
        }

        String describe() {
            return String.format("cushion %.1f ms (%d raises), step %.1f ms, low point %.1f to %.1f ms, least raw %.1f ms, fine %d+%d, pads %d, drops %d (%d trims), underruns %d",
                Level.ms(lv.cushion), lv.raises, Level.ms(lv.step), Level.ms(leastLow), Level.ms(mostLow), Level.ms(leastRaw), lv.longer, lv.shorter, lv.pads, lv.drops, lv.trims, track.underruns);
        }

        // The smoothed low point stayed within the band of the cushion, with
        // slack: on ordinary outputs a mixer period holds one block more or
        // less as the two clocks and the jitter shift the blocks against the
        // steps, and the low point follows the lower ones.
        boolean inBand() {
            int slack = Level.frames(track.p.fast ? 1.5 : 5.5);
            return leastLow >= lv.cushion - lv.band - slack && mostLow <= lv.cushion + lv.band + slack;
        }
    }

    // simulate feeds the arrivals through the rule on path p, as the player
    // does: the level, what waits in the pipe (blocks that arrived at the same
    // moment), the head's advance, the gap since the last block and the
    // underrun count. The extremes count from watchFrom seconds on, except
    // within quiet seconds after each time in events.
    static Run simulate(Path p, List<Double> times, double watchFrom, double[] events, double quiet, long seed) {
        Level.Settings s = SETTINGS != null ? SETTINGS : new Level.Settings();
        int capacity = Level.frames(OLD ? Level.BUFFER_OLD_MS : Level.BUFFER_MS);
        int threshold = OLD ? capacity : Level.startFor(p.fast, s);
        Run run = new Run();
        run.lv = Level.make(p.fast, s, capacity, OLD ? 0 : threshold);
        run.track = new Track(p, threshold, capacity, MODEL_B && !p.fast, new Random(seed + SEED));
        long head = 0;
        long[] recent = new long[40]; // raw levels of the last 200 ms
        Random noise = new Random(seed + SEED + 99);
        boolean blipped = false, backed = false;
        long backBy = 0;
        double prev = -1, nextLine = -1;
        for (int i = 0; i < times.size(); i++) {
            double t = times.get(i);
            if (nextLine < 0) {
                nextLine = t;
            }
            if (t >= nextLine) {
                double mean = 0;
                for (long v : recent) {
                    mean += v;
                }
                run.lines.add(new double[] {t, run.lv.lowPoint(), mean / recent.length, run.track.underruns, run.lv.drops});
                nextLine += 1;
            }
            run.track.until(t);
            int pending = 0;
            for (int j = i + 1; j < times.size() && times.get(j) <= t; j++) {
                pending += Level.BLOCK;
            }
            long reading = run.track.played;
            if (NOISE && noise.nextInt(100) == 0) {
                reading += noise.nextBoolean() ? 1 : -1;
            }
            if (BLIP_AT >= 0 && !blipped && t >= BLIP_AT) {
                reading += 333;
                blipped = true;
            }
            if (BACK_AT >= 0 && t >= BACK_AT && !backed) {
                backBy = BACK < 0 ? run.track.played : BACK; // BACK < 0: the counter starts again from 0
                backed = true;
            }
            reading -= backBy;
            // Through the head as the player reads it.
            long seen = run.lv.head((int) reading, run.track.written, prev < 0 ? 0 : Math.round((t - prev) * Level.RATE));
            long level = run.track.written - seen;
            run.headError = seen - run.track.played;
            if (BACK_AT >= 0 && t >= BACK_AT + 1) {
                run.worstHeadError = Math.max(run.worstHeadError, Math.abs(run.headError));
            }
            recent[i % recent.length] = run.track.written - run.track.played;
            int advance = (int) (seen - head);
            head = seen;
            int gap = prev < 0 ? 0 : (int) Math.round((t - prev) * Level.RATE);
            prev = t;
            long caught = run.lv.caughtUp;
            run.lv.next((int) level, pending, advance, gap, run.track.underruns, Level.BLOCK);
            if (run.lv.caughtUp > caught) {
                run.caughtUntil = t;
            }
            run.stalled |= run.lv.stalled();
            long refused = run.track.refused;
            run.track.wrote(run.lv.pad + run.lv.out, t);
            boolean watch = t >= watchFrom;
            if (watch) {
                run.refusedLate += run.track.refused - refused;
            }
            for (double e : events) {
                if (t >= e && t < e + quiet) {
                    watch = false;
                }
            }
            if (watch && run.lv.lowPoint() >= 0) {
                if (run.longer0 < 0) {
                    run.longer0 = run.lv.longer;
                    run.shorter0 = run.lv.shorter;
                }
                run.leastLow = Math.min(run.leastLow, run.lv.lowPoint());
                run.mostLow = Math.max(run.mostLow, run.lv.lowPoint());
                run.leastRaw = Math.min(run.leastRaw, level);
            }
        }
        return run;
    }

    static final double SETTLE = 15;

    // The self-test: blocks paced by the phone's clock for 30 s, the output
    // slow to start. The start costs the trim (at most a step, crossfaded)
    // and nothing else is cut unless the pile-up is more than 120 ms above
    // the cushion; the rest runs off at 1 %, so the low point comes down by
    // 10 ms a second (8 or more from the 3rd line to the 7th), and is within 5 ms of the
    // cushion, the level within 10 ms of where it ends, by the 18th line
    // (17 s: a pile-up at the line takes 13 s, after a start of up to 2 s);
    // no underrun, the step learned.
    static void selfTest(Path p) {
        Run r = simulate(p, arrivals(30, 0, 0.3, 1, NONE, NONE, NONE, false), SETTLE, new double[0], 0, 11);
        double[] second = r.lines.get(1), third = r.lines.get(2), seventh = r.lines.get(6), line18 = r.lines.get(17), last = r.lines.get(r.lines.size() - 1);
        String name = p.name + tag(p) + ", self-test of 30 s: " + r.describe() + String.format(", low point at the 2nd line %.1f ms, the 3rd %.1f, the 7th %.1f, the 18th %.1f (level %.1f, at the end %.1f), run off %.1f ms",
            Level.ms(second[1]), Level.ms(third[1]), Level.ms(seventh[1]), Level.ms(line18[1]), Level.ms(line18[2]), Level.ms(last[2]), Level.ms(r.lv.caughtUp));
        long cuts = r.lv.drops - r.lv.trims;
        check(r.lv.pads == 1 && r.lv.trims <= 1 && (cuts == 0 || cuts == 1 && second[1] > r.lv.cushion + Level.CATCH_LINE) && r.dropsSince(5) == 0, name + ": coarse corrections");
        check(r.lv.startDiscardMost <= r.lv.step, name + ": the start discarded " + Level.ms(r.lv.startDiscardMost) + " ms of the first sound");
        check(r.track.underruns == 0, name + ": underruns");
        check(seventh[1] <= Math.max(r.lv.cushion + Level.frames(5), Math.min(third[1], r.lv.cushion + Level.CATCH_LINE + r.lv.band) - Level.frames(32)), name + ": the low point did not come down 8 ms a second or more");
        check(line18[1] >= 0 && Math.abs(line18[1] - r.lv.cushion) <= Level.frames(5), name + ": low point at the 18th line");
        check(Math.abs(line18[2] - last[2]) <= Level.frames(10), name + ": level at the 18th line");
        check(Math.abs(r.lv.lowPoint() - r.lv.cushion) <= Level.frames(3), name + ": low point at the end " + Level.ms(r.lv.lowPoint()));
        check(r.lv.step == p.step, name + ": step learned " + r.lv.step);
        check(r.lv.raises == 0, name + ": cushion raised");
        done(name);
    }

    // The same after a pause of 2 s: 17 s after the sound comes back the low
    // point is within 5 ms of the cushion and the level within 10 ms of where
    // it ends, with no underrun once the output pulls again; nothing cut but
    // the trims (and a pile-up beyond 120 ms).
    static void resume(Path p) {
        double[][] pause = {{20, 2}};
        Run r = simulate(p, arrivals(45, 0, 0.3, 7, pause, NONE, NONE, false), 40, new double[0], 0, 17);
        double[] back = r.lineAt(39), soon = r.lineAt(23), last = r.lines.get(r.lines.size() - 1);
        String name = p.name + tag(p) + ", sound back after 2 s: " + r.describe() + String.format(", 17 s after: low point %.1f ms, level %.1f ms (at the end %.1f)",
            Level.ms(back[1]), Level.ms(back[2]), Level.ms(last[2]));
        check(r.lv.pads == 2 && r.lv.drops - r.lv.trims <= 2 && r.dropsSince(27) == 0, name + ": coarse corrections");
        check(r.lv.startDiscardMost <= r.lv.step, name + ": a start discarded " + Level.ms(r.lv.startDiscardMost) + " ms of the first sound");
        check(back[1] >= 0 && Math.abs(back[1] - r.lv.cushion) <= Level.frames(5), name + ": low point 17 s after");
        check(Math.abs(back[2] - last[2]) <= Level.frames(10), name + ": level 17 s after");
        check(soon[3] == last[3], name + ": underruns after the output pulled again");
        check(r.lv.raises == 0, name + ": a pause raised the cushion");
        done(name);
    }

    // A clock difference for ten minutes: nothing coarse after the start, no
    // underrun, the low point within the band, one fine step per frame of drift.
    static void clock(Path p, double ppm) {
        double seconds = 600;
        Run r = simulate(p, arrivals(seconds, ppm, 2, 2, NONE, NONE, NONE, false), SETTLE, new double[0], 0, 12);
        Level lv = r.lv;
        String name = p.name + tag(p) + ", " + ppm + " ppm for 10 minutes: " + r.describe();
        common(r, name);
        check(lv.pads == 1 && r.dropsSince(SETTLE) == 0, name + ": coarse corrections after the start");
        check(r.track.underruns <= 1 && lv.raises == 0, name + ": underruns");
        check(r.inBand(), name + ": low point left the band");
        check(r.leastRaw > 0, name + ": the track ran dry");
        double drift = Math.abs(ppm) * 1e-6 * Level.RATE * (seconds - SETTLE);
        long steps = ppm > 0 ? lv.shorter - r.shorter0 : lv.longer - r.longer0;
        long wrong = ppm > 0 ? lv.longer - r.longer0 : lv.shorter - r.shorter0;
        check(Math.abs(steps - drift) <= drift * 0.05 + 2 * lv.band + 20, name + ": " + steps + " fine steps for " + drift + " frames of drift");
        // The low point moves by a block now and then (see inBand): a few
        // steps the other way.
        check(wrong <= drift * 0.01 + 20, name + ": " + wrong + " fine steps the wrong way");
        done(name);
    }

    // Late periods of 15 to 27 ms once a minute, each followed by the burst of
    // what was held, on top of a clock difference. No drop ever (an underrun
    // never leads to a pad that leads to a drop), at most one pad per late
    // period, the cushion raised only after underruns and never past its cap,
    // and the low point back at the cushion at the end.
    static void late(Path p, double ppm) {
        Run r = simulate(p, arrivals(600, ppm, 2, 3, NONE, NONE, NONE, true), SETTLE, new double[0], 0, 13);
        Level lv = r.lv;
        String name = p.name + tag(p) + ", late periods once a minute, " + ppm + " ppm: " + r.describe();
        common(r, name);
        // A late period's burst can be dropped once it has kept the low point
        // high for half a second: at most one drop per late period besides
        // the pads' trims.
        check(lv.drops <= 2 * lv.pads + 10 && lv.trims <= lv.pads, name + ": drops");
        check(lv.pads <= 1 + 10, name + ": pads");
        check(lv.raises <= r.track.underruns + lv.pads && lv.cushion <= lv.cushionMax, name + ": raises");
        check(Math.abs(lv.lowPoint() - lv.cushion) <= Level.frames(4), name + ": low point at the end " + Level.ms(lv.lowPoint()));
        done(name);
    }

    // The input stops for two seconds: the track runs dry, the first block
    // after it is padded once, and a pause raises no cushion.
    static void pause(Path p) {
        double[][] pause = {{20, 2}};
        Run r = simulate(p, arrivals(60, 50, 2, 4, pause, NONE, NONE, false), SETTLE, new double[] {20}, 2 + SETTLE, 14);
        Level lv = r.lv;
        String name = p.name + tag(p) + ", pause of 2 s: " + r.describe();
        common(r, name);
        check(lv.pads == 2 && lv.drops <= 6 && r.dropsSince(27) == 0, name + ": coarse corrections");
        check(r.track.underruns >= 1, name + ": the pause did not run the track dry");
        check(lv.raises == 0, name + ": a pause raised the cushion");
        check(r.inBand(), name + ": low point after the resume");
        done(name);
    }

    // 60 ms of extra sound at once in steady play: one coarse drop where 60 ms
    // is beyond the drop line (40 ms, or two steps of 40 ms), then back in
    // the band.
    static void burst(Path p) {
        double[][] burst = {{20, 12}};
        Run r = simulate(p, arrivals(80, -30, 2, 5, NONE, burst, NONE, false), SETTLE, new double[] {20}, 25, 15);
        Level lv = r.lv;
        // 60 ms is more than a step above the cushion on every path: one drop,
        // at once where it is beyond the drop line for bursts (40 ms, or two
        // steps), otherwise after half a second.
        boolean beyond = true;
        String name = p.name + tag(p) + ", burst of 60 ms: " + r.describe();
        common(r, name);
        long forBurst = (long) (r.lineAt(30)[4] - r.lineAt(19.5)[4]);
        check(forBurst == 1 && r.dropsSince(30) == 0 && lv.pads == 1, name + ": " + forBurst + " drops for the burst");
        check(r.track.underruns <= 1 && lv.raises == 0, name + ": underruns");
        check(r.inBand(), name + ": low point after the burst");
        check(beyond, name);
        done(name);
    }

    // Half a second of sound at once (adb handing over what it held): more
    // than the track takes. It is dropped from the input as one coarse drop,
    // and the full track refuses nothing.
    static void flood(Path p) {
        double[][] burst = {{20, 100}};
        Run r = simulate(p, arrivals(40, 0, 1, 26, NONE, burst, NONE, false), 19, new double[0], 0, 26);
        Level lv = r.lv;
        String name = p.name + tag(p) + ", 500 ms at once: " + r.describe() + ", overflows " + lv.overflows;
        common(r, name);
        check(lv.overflows >= 1 && lv.overflows <= 2, name + ": overflow drops");
        done(name);
    }

    // Sound lost upstream for longer than the cushion (a stall, not a pause):
    // the track underruns, the cushion goes up 5 ms, one pad, no drop.
    static void lost(Path p) {
        double hold = p.step / (double) Level.RATE + 0.03;
        double[][] lost = {{20, hold}};
        Run r = simulate(p, arrivals(60, 0, 2, 6, lost, NONE, NONE, false), 20 + SETTLE, new double[0], 0, 16);
        Level lv = r.lv;
        String name = p.name + tag(p) + ", " + Math.round(hold * 1000) + " ms lost: " + r.describe();
        common(r, name);
        check(r.track.underruns >= 1, name + ": no underrun");
        check(lv.pads == 2 && lv.drops <= 4, name + ": coarse corrections");
        check(lv.raises == 1, name + ": cushion not raised once");
        check(r.inBand(), name + ": low point afterwards");
        done(name);
    }

    // Lumps for two minutes (point A of the phone run with pauses): the step
    // learned from the head's advances although the measurements are never
    // close together, the track never full, the low point back at the
    // cushion, and the level not stuck high.
    static void lumpy(Path p) {
        Run r = simulate(p, lumps(120, 21), 30, new double[0], 0, 21);
        Level lv = r.lv;
        String name = p.name + tag(p) + ", input in lumps of 20 to 100 ms: " + r.describe() + String.format(", level %.1f ms", Level.ms(lv.smoothed()));
        common(r, name);
        check(lv.step == p.step, name + ": step learned " + lv.step);
        // Lumps of up to 100 ms need a larger cushion; each underrun or
        // starving gap raises it, so after the start only a few happen (the
        // first lump is all the track has until the second comes). The low
        // point of a second moves with the gaps it happens to hold.
        long late = r.track.underruns - (long) r.lineAt(30)[3];
        check(late <= 2 + 2 * lv.raises && lv.raises <= 6, name + ": " + late + " underruns after 30 s");
        check(Math.abs(lv.lowPoint() - lv.cushion) <= Level.frames(15), name + ": low point at the end " + Level.ms(lv.lowPoint()));
        // At most a lump on top of the low point (0.5.2 on the phone sat at
        // 100 ms with the low point 80 to 90 ms above the cushion).
        check(lv.smoothed() <= lv.cushion + p.step + Level.frames(100), name + ": level stuck high");
        // The low point of a second moves with the gaps it holds: that alone
        // is no reason for a drop.
        check(r.dropsSince(30) <= 2, name + ": " + r.dropsSince(30) + " drops after 30 s");
        done(name);
    }

    // Pauses of 3.5, 10 and 30 s: never taken for a lost output (0.5.2 ended
    // the player with exit 4 after such pauses in Model B), one pad each, no
    // cushion raised.
    static void longPauses(Path p) {
        double[][] pauses = {{20, 3.5}, {40, 10}, {70, 30}};
        Run r = simulate(p, arrivals(130, 0, 1, 22, pauses, NONE, NONE, false), 115, new double[0], 0, 22);
        Level lv = r.lv;
        String name = p.name + tag(p) + ", pauses of 3.5, 10 and 30 s: " + r.describe();
        common(r, name);
        check(lv.pads == 4 && lv.drops <= 12 && lv.startDiscardMost <= lv.step, name + ": coarse corrections");
        check(lv.raises == 0, name + ": a pause raised the cushion");
        check(Math.abs(lv.lowPoint() - lv.cushion) <= Level.frames(5), name + ": low point at the end " + Level.ms(lv.lowPoint()));
        done(name);
    }

    // Jittery input on the fast path (blocks up to 6 or 10 ms late): a gap
    // pads only when less than a step is left (0.5.2 padded 2079 and 3742
    // times in 300 s).
    static void jitter(Path p, double ms) {
        Run r = simulate(p, arrivals(300, 0, ms, 23, NONE, NONE, NONE, false), SETTLE, new double[0], 0, 23);
        Level lv = r.lv;
        String name = p.name + tag(p) + ", input jitter of " + ms + " ms for 300 s: " + r.describe();
        common(r, name);
        check(lv.pads <= 5 && lv.raises <= 3 && r.dropsSince(SETTLE) <= lv.pads, name + ": coarse corrections");
        check(r.track.underruns <= 2, name + ": underruns");
        done(name);
    }

    // 100 ms of input lost every 10 s for two minutes raises the cushion;
    // ten clean minutes bring it back to where it started, 5 ms per three
    // minutes. With a cap of 15 ms it never goes past 15.
    // 100 ms of input lost every 10 s for two minutes raises the cushion to
    // its cap; it comes down only after 20 quiet minutes, then 5 ms every
    // three minutes, back to where it started. With a cap of 15 ms it never
    // goes past 15.
    static void decay(Path p) {
        double[][] lost = new double[12][];
        for (int i = 0; i < 12; i++) {
            lost[i] = new double[] {10 + 10 * i, 0.1};
        }
        double end = 130 + 20 * 60 + 7 * 180 + 10;
        Run r = simulate(p, arrivals(end, 0, 1, 24, lost, NONE, NONE, false), end - 5, new double[0], 0, 24);
        Level lv = r.lv;
        String name = p.name + tag(p) + ", 100 ms lost every 10 s, then 41 clean minutes: " + r.describe() + ", lowered " + lv.lowers + " times";
        common(r, name);
        int top = Math.min(lv.cushionMax, lv.cushionStart + (int) lv.raises * lv.raise);
        check(lv.raises >= 2 && lv.lowers == (top - lv.cushionStart + lv.raise - 1) / lv.raise && lv.cushion == lv.cushionStart,
            name + ": the cushion did not come back");
        Run early = simulate(p, arrivals(130 + 19 * 60, 0, 1, 24, lost, NONE, NONE, false), 1200, new double[0], 0, 24);
        Run first = simulate(p, arrivals(130 + 21 * 60, 0, 1, 24, lost, NONE, NONE, false), 1300, new double[0], 0, 24);
        check(early.lv.lowers == 0 && first.lv.lowers == 1, name + ": lowered " + early.lv.lowers + " times 19 minutes after the last loss, " + first.lv.lowers + " after 21");
        done(name);
        SETTINGS = new Level.Settings();
        SETTINGS.cushionMaxMs = 15;
        r = simulate(p, arrivals(130, 0, 1, 25, lost, NONE, NONE, false), 125, new double[0], 0, 25);
        SETTINGS = null;
        name = p.name + ", the same with a cap of 15 ms: " + r.describe();
        check(r.lv.cushion <= Level.frames(15) && r.lv.cushionMax == Level.frames(15) && r.lv.raises >= 1, name + ": cap");
        done(name);
    }

    // A rare loss, 30 ms every five minutes for an hour: the cushion rises
    // until it holds, and then stays (0.5.3 lowered it after three quiet
    // minutes, just before each next loss: an underrun every time).
    static void rare(Path p) {
        double[][] lost = new double[12][];
        for (int i = 0; i < 12; i++) {
            lost[i] = new double[] {60 + 300 * i, 0.03};
        }
        Run r = simulate(p, arrivals(3600, 0, 1, 27, lost, NONE, NONE, false), 3590, new double[0], 0, 27);
        Level lv = r.lv;
        long late = r.track.underruns - (long) r.lineAt(1800)[3];
        String name = p.name + tag(p) + ", 30 ms lost every 5 minutes for an hour: " + r.describe() + ", lowered " + lv.lowers + " times";
        common(r, name);
        check(late <= 1 && lv.lowers == 0, name + ": " + late + " underruns in the second half hour");
        done(name);
    }

    // Head readings with noise (one in a hundred a frame off) and a blip of
    // 333 frames ahead: the step is learned all the same (0.5.3 fell to 1 ms
    // and filled the track on the 20 and 40 ms paths), and the level is not
    // left high (0.5.3 stayed 7 to 10 ms high after the blip).
    static void noisy(Path p) {
        NOISE = true;
        BLIP_AT = 30;
        Run r = simulate(p, arrivals(120, 0, 1, 28, NONE, NONE, NONE, false), 60, new double[0], 0, 28);
        NOISE = false;
        BLIP_AT = -1;
        Level lv = r.lv;
        String name = p.name + tag(p) + ", noisy head readings and a blip: " + r.describe() + ", glitches " + lv.glitches;
        common(r, name);
        check(lv.step == p.step, name + ": step " + lv.step);
        check(r.inBand() && Math.abs(lv.lowPoint() - lv.cushion) <= Level.frames(3), name + ": low point at the end " + Level.ms(lv.lowPoint()));
        check(r.track.underruns == 0 && r.dropsSince(SETTLE) == 0, name + ": underruns or drops");
        done(name);
    }

    // What a start costs (point 2 of the fourth check: 0.5.4 played the
    // start whole, then cut 30 to 220 ms about 1.2 s into the sound), with the
    // output starting 30, 75 or 120 ms after the threshold, at once or in two
    // steps (a further 40 or 120 ms): the trim (at most a step, crossfaded),
    // then the pile-up runs off at 1 %; only a pile-up of more than 120 ms
    // above the cushion is cut, once, crossfaded. Prints one line per case,
    // the numbers the README gives.
    static void startCost(Path p) {
        for (double wake : new double[] {-1, 0.040, 0.120}) {
            for (double delay : new double[] {0.030, 0.075, 0.120}) {
                START_DELAY = delay;
                WAKE_WAIT = wake;
                TWO_STEP = wake >= 0;
                Run r = simulate(p, arrivals(40, 0, 0.3, 30, NONE, NONE, NONE, false), 30, new double[0], 0, 30);
                TWO_STEP = false;
                START_DELAY = WAKE_WAIT = -1;
                Level lv = r.lv;
                double pileUp = Level.ms(r.lineAt(1)[1] - lv.cushion);
                long cuts = lv.drops - lv.trims;
                String name = String.format("%s%s, start: output after %.0f ms%s: trimmed %.1f ms, cut %.1f ms in %d, run off %.1f ms at 1 %% until %.1f s, low point a second in %.1f ms above the cushion, at 5 s %.1f, at 10 s %.1f",
                    p.name, tag(p), delay * 1000, wake >= 0 ? String.format(" and %.0f ms more", wake * 1000) : "", Level.ms(lv.startDiscardMost),
                    Level.ms(lv.droppedFrames - lv.startDiscardMost), cuts, Level.ms(lv.caughtUp), r.caughtUntil, pileUp,
                    Level.ms(r.lineAt(5)[1] - lv.cushion), Level.ms(r.lineAt(10)[1] - lv.cushion));
                common(r, name);
                check(lv.startDiscardMost <= lv.step && lv.trims <= 1, name + ": the trim");
                check(cuts == 0 && pileUp <= 125 || cuts == 1 && pileUp > 120, name + ": " + cuts + " cuts besides the trim");
                check(r.caughtUntil < 17 && Math.abs(lv.lowPoint() - lv.cushion) <= Level.frames(3), name + ": not back by 17 s");
                check(r.track.underruns == 0, name + ": underruns");
                System.out.println("cost " + name);
                done(name);
            }
        }
    }

    // Before Android 12 the track (100 ms) starts only when it is full: a
    // start fills it with silence, and the blocks that come while the output
    // starts find it full. 0.5.4 dropped them one overflow at a time (about
    // 14 per start); now the whole excess goes as one drop, before any of the
    // sound is written, and a start and a resume after 2 s cost what the line
    // says. No underrun, nothing refused, back at the cushion by 15 s.
    static void oldStart(Path p) {
        OLD = true;
        double[][] pause = {{20, 2}};
        Run r = simulate(p, arrivals(45, 0, 0.3, 31, pause, NONE, NONE, false), 40, new double[0], 0, 31);
        OLD = false;
        Level lv = r.lv;
        long beforePause = (long) r.lineAt(19.9)[4];
        String name = String.format("%s%s, 100 ms buffer that starts when full (before Android 12), start and resume after 2 s: %s, overflows %d, dropped %.1f ms, run off %.1f ms",
            p.name, tag(p), r.describe(), lv.overflows, Level.ms(lv.droppedFrames), Level.ms(lv.caughtUp));
        common(r, name);
        check(lv.pads == 2 && lv.overflows <= 2 * 2 && beforePause <= 4 && lv.drops - beforePause <= 4, name + ": coarse corrections per start");
        check(r.track.underruns - (long) r.lineAt(25)[3] == 0, name + ": underruns after the resume");
        check(Math.abs(lv.lowPoint() - lv.cushion) <= Level.frames(3), name + ": low point at the end " + Level.ms(lv.lowPoint()));
        System.out.println("old " + name);
        done(name);
    }

    // The counter steps back for good, by less than the buffer (0.5.4 kept
    // the old largest reading as the head, so the level read high for good:
    // 10 ms low on the fast path at 480 frames, an underrun every few pulls
    // at 4800, the output taken for lost at 14000), or starts again from 0
    // early in a track. A second later the head is the real one again, within
    // a frame; at most one underrun and one raise of the cushion for it.
    static void stepBack(Path p, long back, double at) {
        stepBack(p, back, at, 29);
    }

    static void stepBack(Path p, long back, double at, long seed) {
        BACK_AT = at;
        BACK = back;
        Run r = simulate(p, arrivals(90, 30, 1, seed, NONE, NONE, NONE, false), at + 15, new double[0], 0, seed);
        Level lv = r.lv;
        long late = r.track.underruns - (long) r.lineAt(at)[3];
        String name = p.name + tag(p) + (back < 0 ? ", the counter starts again from 0 at " + at + " s" : ", the counter steps back " + back + " frames at " + at + " s")
            + ": " + r.describe() + ", shifts " + lv.shifts + ", head off by " + r.worstHeadError + " at the most";
        common(r, name);
        check(r.worstHeadError <= 1 && Math.abs(r.headError) <= 1, name + ": the head is not the real one");
        check(late <= 1 && lv.raises <= 1, name + ": " + late + " underruns after it");
        check(Math.abs(lv.lowPoint() - lv.cushion) <= Level.frames(3), name + ": low point at the end " + Level.ms(lv.lowPoint()));
        done(name);
        BACK_AT = -1;
    }

    // The counter starts again from 0 half a second or more into a track on
    // the 40 ms path, the output 30 ms slow to start (the fifth check: 0.5.5
    // found the head exactly but settled 2.6 ms low, from the fine steps it
    // took on the levels read before its check): the level of the last 20 s
    // within 0.5 ms of the same run without the reset.
    static void resetSettles() {
        START_DELAY = 0.030;
        for (long seed : new long[] {33, 38, 52, 64, 66}) {
            double clean = meanLevel(simulate(DEEP, arrivals(60, 0, 1, seed, NONE, NONE, NONE, false), 40, new double[0], 0, seed), 40, 60);
            for (double at : new double[] {0.5, 1, 5}) {
                BACK_AT = at;
                BACK = -1;
                Run r = simulate(DEEP, arrivals(60, 0, 1, seed, NONE, NONE, NONE, false), 40, new double[0], 0, seed);
                double level = meanLevel(r, 40, 60);
                String name = String.format("deep buffer (40 ms steps)%s, draw %d, the counter starts again from 0 at %.1f s: the level of the last 20 s %.2f ms, %.2f without the reset; shifts %d",
                    tag(DEEP), seed, at, Level.ms(level), Level.ms(clean), r.lv.shifts);
                check(Math.abs(level - clean) <= Level.frames(0.5) && r.lv.shifts == 1 && Math.abs(r.headError) <= 1, name);
                done(name);
                BACK_AT = -1;
            }
        }
        START_DELAY = -1;
    }

    static double meanLevel(Run r, double from, double to) {
        double sum = 0;
        int n = 0;
        for (double[] l : r.lines) {
            if (l[0] >= from && l[0] < to) {
                sum += l[2];
                n++;
            }
        }
        return sum / n;
    }

    // feed calls next with a steady head: a step every step's time, the level
    // given, gaps of a block, the underrun count given. Returns lv.
    static Level feed(Level lv, int blocks, int level, int step, long underruns, long[] clock) {
        for (int b = 0; b < blocks; b++) {
            long t0 = clock[0];
            clock[0] += Level.BLOCK;
            int adv = (int) ((clock[0] / step - t0 / step) * step);
            lv.next(level, 0, adv, Level.BLOCK, underruns, Level.BLOCK);
        }
        return lv;
    }

    static Level started(int cushionLevel, long[] clock) {
        Level lv = Level.make(false, new Level.Settings(), 6240, 2400);
        lv.next(0, 0, 0, 0, 0, Level.BLOCK); // the start's pad
        feed(lv, 200, cushionLevel, 960, 0, clock); // a second at the level given
        return lv;
    }

    // The gates, each on its own.
    static void gates() {
        long[] clock = {0};
        // The settled gate: an underrun right after a pad raises nothing.
        Level lv = Level.make(false, new Level.Settings(), 6240, 2400);
        lv.next(0, 0, 0, 0, 0, Level.BLOCK);
        lv.next(lv.fill(true), 0, 0, Level.BLOCK, 1, Level.BLOCK);
        check(lv.raises == 0, "an underrun before the low point settled raised the cushion");
        feed(lv, 200, 960, 960, 1, clock);
        lv.next(960, 0, 0, Level.BLOCK, 2, Level.BLOCK);
        check(lv.raises == 1, "an underrun in steady play did not raise the cushion");

        // The underrun rule alone (no gap): a pad when less than the fill is
        // there, none when enough is.
        clock[0] = 0;
        lv = started(lv.cushion, clock);
        long pads = lv.pads;
        lv.next(lv.fill(false) + 1, 0, 0, Level.BLOCK, 1, Level.BLOCK);
        check(lv.pads == pads, "an underrun padded a track that held enough");
        lv.next(100, 0, 0, Level.BLOCK, 2, Level.BLOCK);
        check(lv.pads == pads + 1 && lv.pad == lv.fill(false) - 100, "an underrun with too little in the track: pad " + lv.pad);

        // The gap rule alone (no underrun): a long gap pads only when less
        // than a step is left in the track and the pipe.
        clock[0] = 0;
        lv = started(480, clock);
        pads = lv.pads;
        lv.next(lv.step + 10, 0, 0, lv.step + 3 * Level.BLOCK, 0, Level.BLOCK);
        check(lv.pads == pads, "a gap padded a track that held more than a step");
        lv.next(100, lv.step, 0, lv.step + 3 * Level.BLOCK, 0, Level.BLOCK);
        check(lv.pads == pads, "a gap padded although the pipe held a step");
        lv.next(100, 0, 0, lv.step + 3 * Level.BLOCK, 0, Level.BLOCK);
        check(lv.pads == pads + 1, "a gap that left less than a step did not pad");

        // The recovered gate: once back at the cushion, a low point far above
        // is dropped as soon as the window shows it; the next drop comes no
        // sooner than a second later.
        clock[0] = 0;
        lv = started(480, clock);
        long drops = lv.drops;
        int far = lv.cushion + lv.high() + 500;
        int blocksToDrop = 0;
        while (lv.drops == drops && blocksToDrop < 100) {
            feed(lv, 1, far, 960, 0, clock);
            blocksToDrop++;
        }
        int w = lv.window() / Level.BLOCK;
        check(lv.drops == drops + 1 && blocksToDrop >= w && blocksToDrop <= w + 2,
            "the time limit of the window: a low point far above dropped after " + blocksToDrop + " blocks, the window is " + w);
        for (int b = 0; b < 400 && lv.drops == drops + 1; b++) {
            feed(lv, 1, far, 960, 0, clock);
            if (b < 180) {
                check(lv.drops == drops + 1, "a second drop within " + (b + 1) * 5 + " ms of the first");
            }
        }
        check(lv.drops == drops + 2, "no second drop after a second far above");

        // Before the low point came back to the cushion after a pad: a low
        // point far above but within the line is not dropped, it runs off at
        // 1 % (2.4 frames a block); one beyond the line is dropped at once,
        // down to the line, crossfaded.
        clock[0] = 0;
        lv = Level.make(false, new Level.Settings(), 14400, 2400);
        lv.next(0, 0, 0, 0, 0, Level.BLOCK);
        int near = lv.cushion + lv.band + 100; // outside the band, below the trim
        feed(lv, 100, near, 960, 0, clock);
        drops = lv.drops;
        long caught = lv.caughtUp;
        int within = lv.cushion + lv.band + Level.CATCH_LINE - 200;
        feed(lv, 400, within, 960, 0, clock);
        check(lv.trims == 0 && lv.drops == drops && lv.caughtUp - caught >= 400 * 12 / 5 - 3 * 400 / 10,
            "a low point within the line before recovering: drops " + (lv.drops - drops) + ", run off " + (lv.caughtUp - caught) + " frames in 400 blocks");
        int beyondLine = lv.cushion + lv.band + Level.CATCH_LINE + 1000;
        int waited = 0;
        while (lv.drops == drops && waited < 400) {
            feed(lv, 1, beyondLine, 960, 0, clock);
            waited++;
        }
        check(lv.drops == drops + 1 && lv.skip + lv.debtLeft() == 1000 && waited * Level.BLOCK <= lv.window() + 2 * Level.BLOCK,
            "a low point beyond the line before recovering: dropped " + (lv.skip + lv.debtLeft()) + " frames after " + waited * 5 + " ms");

        // Back at the cushion: a low point more than a step above, below the
        // drop line, is dropped after half a second (and a window).
        clock[0] = 0;
        lv = started(480, clock);
        feed(lv, 400, lv.cushion, 960, 0, clock);
        drops = lv.drops;
        int mid = lv.cushion + Math.max(lv.step, Level.frames(10)) + 200;
        waited = 0;
        while (lv.drops == drops && waited < 400) {
            feed(lv, 1, mid, 960, 0, clock);
            waited++;
        }
        check(mid < lv.cushion + lv.high() && waited * Level.BLOCK >= Level.RATE / 2 && waited * Level.BLOCK <= Level.RATE / 2 + lv.window() + 2 * Level.BLOCK,
            "a low point a step above, back at the cushion, dropped after " + waited * 5 + " ms (want half a second and a window)");

        // A drop's rest does not take the first block after a pause.
        clock[0] = 0;
        lv = started(480, clock);
        drops = lv.drops;
        for (int b = 0; b < 100 && lv.drops == drops; b++) {
            feed(lv, 1, far, 960, 0, clock); // a drop of far more than a block
        }
        check(lv.drops == drops + 1 && lv.skip == Level.BLOCK && lv.overflows == 0, "no drop to leave a rest");
        short[] src = new short[2 * Level.BLOCK], dst = new short[2 * (Level.BLOCK + 1)];
        sine(src, 0, 20000, 0.1);
        lv.render(src, Level.BLOCK, dst); // the drop's first block: saved for its crossfade
        lv.next(0, 0, 0, Level.PAUSE, 0, Level.BLOCK);
        check(lv.skip == 0 && lv.pad > 0, "after a pause: skip " + lv.skip + ", pad " + lv.pad);
        sine(src, 7, 20000, 0.1);
        int n = lv.render(src, Level.BLOCK, dst);
        boolean asIs = n == Level.BLOCK;
        for (int i = 0; i < 2 * n; i++) {
            asIs &= dst[i] == src[i];
        }
        check(asIs, "the first sound after a pause was crossfaded with what a drop before it left");

        // The step: one odd advance among many (a single reading) does not
        // pull the greatest common divisor down.
        lv = Level.make(false, new Level.Settings(), 9600, 2400);
        lv.next(0, 0, 0, 0, 0, Level.BLOCK);
        for (int b = 0; b < 200; b++) {
            int adv = b == 50 ? 500 : b % 3 == 0 ? 960 : b % 3 == 1 ? 1920 : 0;
            lv.next(2000, 0, adv, Level.BLOCK, 0, Level.BLOCK);
        }
        check(lv.step == 960, "one odd advance moved the step to " + lv.step);
        // Advances of a frame or two (a reading a frame ahead, then the real
        // one) are noise: the step is learned from the rest. It starts at the
        // ordinary path's 40 ms guess here.
        lv = Level.make(false, new Level.Settings(), 9600, 2400);
        lv.next(0, 0, 0, 0, 0, Level.BLOCK);
        for (int b = 0; b < 200; b++) {
            int adv = b % 4 == 0 ? 959 + b % 3 : b % 10 == 1 ? 1 : 0;
            lv.next(2000, 0, adv, Level.BLOCK, 0, Level.BLOCK);
        }
        check(Math.abs(lv.step - 960) <= 1, "with frames of noise the step is " + lv.step);

        // The stall limit: 2.9 s of a head standing still with a pull's worth
        // waiting is not yet a lost output, 3.1 s is; a rest smaller than a
        // step that the output waits on (Model B) never is.
        clock[0] = 0;
        lv = started(2000, clock);
        for (int b = 0; b < 580; b++) {
            lv.next(2000, 0, 0, Level.BLOCK, 0, Level.BLOCK);
        }
        check(!lv.stalled(), "stalled after 2.9 s");
        for (int b = 0; b < 40; b++) {
            lv.next(2000, 0, 0, Level.BLOCK, 0, Level.BLOCK);
        }
        check(lv.stalled(), "not stalled after 3.1 s");
        clock[0] = 0;
        lv = started(2000, clock);
        for (int b = 0; b < 1000; b++) {
            lv.next(lv.step - 1, 0, 0, Level.BLOCK, 0, Level.BLOCK);
        }
        check(!lv.stalled(), "a rest under a step taken for a lost output");

        // Hysteresis of the drop of a high low point: a low point that dips
        // just under the line, but not to half of it, keeps its half second
        // running, and is dropped.
        clock[0] = 0;
        lv = started(480, clock);
        drops = lv.drops;
        int above = Math.max(lv.step, Level.frames(10));
        for (int b = 0; b < 400 && lv.drops == drops; b++) {
            int lvl = (b / 20) % 2 == 0 ? lv.cushion + above + 100 : lv.cushion + above - 100;
            feed(lv, 1, lvl, 960, 0, clock);
        }
        check(lv.drops == drops + 1, "a low point that dips just under the line was never dropped");

        // A gap that leaves less than a step raises the cushion in steady play.
        clock[0] = 0;
        lv = started(480, clock);
        long raises = lv.raises;
        lv.next(100, 0, 0, lv.step + 3 * Level.BLOCK, 0, Level.BLOCK);
        check(lv.raises == raises + 1 && lv.pad > 0, "a starving gap did not raise the cushion");

        // An overflow drops down to the cushion and a step, from the input.
        clock[0] = 0;
        lv = started(480, clock);
        lv.next(200, 5800, 0, Level.BLOCK, 0, Level.BLOCK);
        long planned = lv.skip + lv.debtLeft();
        check(lv.overflows == 1 && planned == 200 + 5800 + Level.BLOCK - (lv.cushion + lv.step + Level.BLOCK), "an overflow planned to drop " + planned);

        // Once the output has pulled (here once since the pad) an overflow
        // drops only what is there (the block and the pipe), not the blocks
        // to come.
        lv = Level.make(false, new Level.Settings(), 14400, 2400);
        lv.next(0, 0, 0, 0, 0, Level.BLOCK);
        lv.next(3000, 0, 960, Level.BLOCK, 0, Level.BLOCK);
        lv.next(14400 - 100, 0, 0, Level.BLOCK, 0, Level.BLOCK);
        check(lv.overflows == 1 && lv.skip == Level.BLOCK && lv.debtLeft() == 0, "an overflow after the first pull planned " + (lv.skip + lv.debtLeft()));
        clock[0] = 0;
        lv = started(480, clock);
        lv.next(14400 - 100, 0, 960, Level.BLOCK, 0, Level.BLOCK);
        check(lv.overflows == 1 && lv.skip == Level.BLOCK && lv.debtLeft() == 0, "an overflow in steady play planned " + (lv.skip + lv.debtLeft()));

        // The pad never passes the buffer: a cushion of 60 ms and a step of
        // 20 ms on a track of 50 ms.
        lv = new Level(2880, 2880, 240, 96, 0, 2400, 2400, false, 960);
        lv.next(0, 0, 0, 0, 0, Level.BLOCK);
        check(lv.pad == 2400 - Level.BLOCK && lv.fill(true) == 2400 - Level.BLOCK, "pad " + lv.pad + " on a buffer of 2400");
        done("the gates: settled, underrun, gap, recovered, persistent, window time, drop after pause, stall, pad cap");
        learning();
        decayGates();
        startGates();
    }

    // learn feeds advances (0: the head did not move) to a fresh rule on
    // the ordinary path, which guesses 40 ms until it learns the step.
    static Level learnFrom(int[] advances, int repeat) {
        Level lv = Level.make(false, new Level.Settings(), 14400, 2400);
        lv.next(0, 0, 0, 0, 0, Level.BLOCK);
        for (int i = 0; i < repeat; i++) {
            for (int a : advances) {
                lv.next(3000, 0, a, Level.BLOCK, 0, Level.BLOCK);
            }
        }
        return lv;
    }

    // The step from the head's advances, each part of the rule on its own.
    static void learning() {
        // The smallest advance that recurs is two steps: its half explains
        // all (lumps that read the head every two or three steps).
        Level lv = learnFrom(new int[] {1920, 0, 0, 2880, 0, 0, 1920, 0, 2880, 0}, 20);
        check(lv.step == 960, "advances of two and three steps: step " + lv.step);
        // Advances 12 frames off a 4 ms step (192): within the 16 frames
        // allowed, though more than a twentieth of the step.
        Level f = new Level(288, 1920, 240, 48, 0, 14400, 480, false, 480); // guessing 10 ms
        f.next(0, 0, 0, 0, 0, Level.BLOCK);
        int[] jitter = {192, 192, 204, 384, 396, 192};
        for (int i = 0; i < 120; i++) {
            f.next(1000, 0, jitter[i % jitter.length], Level.BLOCK, 0, Level.BLOCK);
        }
        check(f.step == 192, "advances 12 frames off a step of 192: step " + f.step);
        // Fewer than eight advances, none recurring: the smallest is taken;
        // fewer than four: nothing is learned yet.
        lv = learnFrom(new int[] {960, 0, 1940, 0, 2900, 0, 3880, 0, 4810, 0, 0, 0}, 1);
        check(lv.step == 960, "five advances, none twice: step " + lv.step);
        lv = learnFrom(new int[] {960, 0, 1920, 0, 2880, 0, 0, 0, 0, 0, 0, 0}, 1);
        check(lv.step == 1920, "three advances: step " + lv.step + ", want the guess kept");
        // Re-anchored readings (a counter that jumps every 20 readings) give
        // advances of the time since the last good reading: not learned from.
        Level g = Level.make(false, new Level.Settings(), 14400, 2400);
        g.next(0, 0, 0, 0, 0, Level.BLOCK);
        long t = 0, prev = 0;
        for (int i = 0; i < 800; i++, t += 240) {
            long real = t / 960 * 960;
            long reading = i % 20 >= 17 ? real + 9000000 : real; // three readings far out
            long h = g.head((int) reading, real + 3000, i == 0 ? 0 : 240);
            g.next((int) (real + 3000 - h), 0, (int) (h - prev), 240, 0, Level.BLOCK);
            prev = h;
        }
        check(g.step == 960 && g.glitches >= 100, "re-anchored readings: step " + g.step + ", glitches " + g.glitches);
        // A step back hidden in a head move (the counter shows 480 where the
        // head moved 960): the check makes it good, exactly.
        Level hb = Level.make(false, new Level.Settings(), 14400, 2400);
        hb.next(0, 0, 0, 0, 0, Level.BLOCK);
        t = 0;
        prev = 0;
        long back = 0, worst = 0;
        for (int i = 0; i < 800; i++, t += 240) {
            long real = t / 960 * 960;
            if (back == 0 && i >= 400 && real > prev) {
                back = 480; // with this move
            }
            long h = hb.head((int) (real - back), real + 3000, i == 0 ? 0 : 240);
            hb.next((int) (real + 3000 - h), 0, (int) (h - prev), 240, 0, Level.BLOCK);
            prev = h;
            if (i > 500) {
                worst = Math.max(worst, Math.abs(h - real));
            }
        }
        check(hb.shifts == 1 && worst == 0, "a step back hidden in a move: " + hb.shifts + " shifts, off by " + worst);
        // Another step back while that check is armed: checked from where it
        // happened; and an underrun soon after a step back (the head waits a
        // whole step): the check counts no readings from it on.
        for (boolean wait : new boolean[] {false, true}) {
            Level two = Level.make(false, new Level.Settings(), 14400, 2400);
            two.next(0, 0, 0, 0, 0, Level.BLOCK);
            t = 0;
            prev = 0;
            back = 0;
            worst = 0;
            long lost = 0, under = 0, real = 0;
            for (int i = 0; i < 900; i++, t += 240) {
                real = Math.max(real, (t - lost) / 960 * 960);
                if (!wait && back == 0 && i >= 400 && real > prev) {
                    back = 480; // hidden in a move
                }
                if (i == (wait ? 400 : 410)) {
                    back += 4800;
                }
                if (wait && i == 412) {
                    lost = 960; // the head waits a step
                    under = 1;
                }
                long h = two.head((int) (real - back), real + 3000, i == 0 ? 0 : 240);
                two.next((int) (real + 3000 - h), 0, (int) (h - prev), 240, under, Level.BLOCK);
                prev = h;
                if (i > 600) {
                    worst = Math.max(worst, Math.abs(h - real));
                }
            }
            check(worst == 0, (wait ? "a step back, then an underrun: " : "two steps back 10 readings apart: ") + two.shifts + " shifts, off by " + worst);
        }
        // An underrun just before a step back (the head waited a step): the
        // check counts no readings from before it.
        Level ub = Level.make(false, new Level.Settings(), 14400, 2400);
        ub.next(0, 0, 0, 0, 0, Level.BLOCK);
        t = 0;
        prev = 0;
        worst = 0;
        long lost2 = 0, under2 = 0, real2 = 0, back2 = 0;
        for (int i = 0; i < 900; i++, t += 240) {
            real2 = Math.max(real2, (t - lost2) / 960 * 960);
            if (i == 390) {
                lost2 = 960;
                under2 = 1;
            }
            if (i == 402) {
                back2 = 480; // a part of a step: no re-anchor gets it exactly, the check must
            }
            long h = ub.head((int) (real2 - back2), real2 + 3000, i == 0 ? 0 : 240);
            ub.next((int) (real2 + 3000 - h), 0, (int) (h - prev), 240, under2, Level.BLOCK);
            prev = h;
            if (i > 600) {
                worst = Math.max(worst, Math.abs(h - real2));
            }
        }
        check(worst == 0, "an underrun, then a step back: " + ub.shifts + " shifts, off by " + worst);
        // A step back just as an edge comes late: the re-anchor lands a step
        // ahead, past what was written; whole steps back, then exact.
        Level ah = Level.make(false, new Level.Settings(), 14400, 2400);
        ah.next(0, 0, 0, 0, 0, Level.BLOCK);
        t = 0;
        prev = 0;
        worst = 0;
        long real3 = 0, back3 = 0;
        for (int i = 0; i < 900; i++, t += 240) {
            long due = t / 960 * 960;
            real3 = i >= 400 && i < 402 ? real3 : due; // the edge at reading 400 comes two readings late
            if (i == 400) {
                back3 = 4800;
            }
            long h = ah.head((int) (real3 - back3), real3 + 700, i == 0 ? 0 : 240);
            ah.next((int) (real3 + 700 - h), 0, (int) (h - prev), 240, 0, Level.BLOCK);
            prev = h;
            if (i > 600) {
                worst = Math.max(worst, Math.abs(h - real3));
            }
        }
        check(worst == 0, "a step back as an edge comes late: " + ah.shifts + " shifts, off by " + worst);
        done("learning the step: two and three steps, 16 frames, few advances, re-anchors; a step back hidden in a move");
    }

    // The cushion's decay: a raise sets the timer and the first-lowering wait
    // back, also after a lowering.
    static void decayGates() {
        long[] clock = {0};
        Level lv = started(480, clock);
        feed(lv, 200 * 60 * 25, 960, 960, 0, clock); // 25 quiet minutes: nothing to lower
        lv.next(100, 0, 0, Level.BLOCK, 1, Level.BLOCK); // an underrun in steady play
        check(lv.raises == 1, "no raise");
        feed(lv, 200 * 60 * 19, lv.fill(false), 960, 1, clock);
        check(lv.lowers == 0, "lowered within 20 minutes of a raise after 25 quiet minutes");
        feed(lv, 200 * 60 * 2, lv.fill(false), 960, 1, clock);
        check(lv.lowers == 1, "not lowered 21 minutes after the raise");
        // Raised again after that lowering: the first lowering waits 20
        // minutes again, not 3.
        lv.cushion = lv.cushionStart + lv.raise; // as if one raise were left
        lv.next(100, 0, 0, Level.BLOCK, 2, Level.BLOCK);
        long lowers = lv.lowers;
        feed(lv, 200 * 60 * 10, lv.fill(false), 960, 2, clock);
        check(lv.lowers == lowers, "lowered within 10 minutes of a raise that came after a lowering");
        done("the decay: a raise restarts the timer and the 20-minute first wait");
    }

    // The start: the trim counts what it discarded; well off the cushion
    // after it came back, a fine step every block; before the output pulls,
    // a block that would overflow drops the whole excess; a coarse drop
    // crossfades.
    static void startGates() {
        long[] clock = {0};
        Level lv = Level.make(false, new Level.Settings(), 14400, 2400);
        lv.next(0, 0, 0, 0, 0, Level.BLOCK);
        feed(lv, 100, lv.cushion + lv.band + 900, 960, 0, clock);
        check(lv.trims == 1 && lv.startDiscardMost == 900 && lv.droppedFrames == 900, "the trim discarded " + lv.droppedFrames + ", counted " + lv.startDiscardMost);
        // Back at the cushion, then three bands above: a step every block.
        lv = started(480, clock);
        feed(lv, 400, lv.cushion, 960, 0, clock);
        long shorter = lv.shorter;
        feed(lv, 300, lv.cushion + 4 * lv.band, 960, 0, clock);
        check(lv.shorter - shorter >= 100, "well off the cushion: " + (lv.shorter - shorter) + " fine steps in 300 blocks");
        // A track that starts only when full, before the output pulls: the
        // block that would overflow drops the whole excess, from the blocks
        // to come too.
        Level old = Level.make(false, new Level.Settings(), 4800, 0);
        old.next(0, 0, 0, 0, 0, Level.BLOCK); // the pad: the buffer less a block
        int full = old.pad;
        old.next(full, 0, 0, Level.BLOCK, 0, Level.BLOCK);
        long planned = old.skip + old.debtLeft();
        old.next(full, 0, 0, Level.BLOCK, 0, Level.BLOCK);
        check(old.overflows == 1 && planned == full - old.cushion - old.step && old.skip == Level.BLOCK, "the first overflow before the output pulls planned " + planned);
        done("the start: the trim counted, a fine step every block, one overflow drop before the first pull");
    }

    // A 997 Hz sine through blocks of 237 to 241 frames in a random order
    // (fine steps, and the start's run-off): every output frame matches the
    // sine at its time within the error of linear interpolation, block edges
    // included. A block of 240 passes bit for bit. Then coarse drops: the
    // output's step from one frame to the next stays within the sine's own
    // and what a 5 ms crossfade adds (a cut without it jumps by up to twice
    // the amplitude).
    static void continuity() {
        double amp = 20000, w = 2 * Math.PI * 997 / Level.RATE;
        Level lv = Level.make(false, new Level.Settings(), 6240, 2400);
        Random r = new Random(7);
        short[] in = new short[2 * Level.BLOCK], out = new short[2 * (Level.BLOCK + 1)];
        double worst = 0;
        int[] sizes = new int[5];
        boolean exact = true;
        for (int b = 0; b < 4000; b++) {
            sine(in, b, amp, w);
            lv.skip = 0;
            lv.out = b == 0 ? Level.BLOCK : Level.BLOCK - 3 + r.nextInt(5);
            int n = lv.render(in, Level.BLOCK, out);
            sizes[n - 237]++;
            for (int j = 0; j < n; j++) {
                double pos = b * Level.BLOCK + (j + 1) * (double) Level.BLOCK / n - 1;
                worst = Math.max(worst, Math.abs(out[2 * j] - amp * Math.sin(w * pos)));
                worst = Math.max(worst, Math.abs(out[2 * j + 1] - amp * Math.cos(w * pos)));
                if (n == Level.BLOCK && (out[2 * j] != in[2 * j] || out[2 * j + 1] != in[2 * j + 1])) {
                    exact = false;
                }
            }
        }
        // Linear interpolation of a sine is off by at most amp w^2 / 8, and
        // rounding in and out adds a sample.
        double bound = amp * w * w / 8 + 1;
        String name = String.format("fine steps: %d, %d, %d, %d, %d blocks of 237 to 241 frames, worst error %.1f (bound %.1f)", sizes[0], sizes[1], sizes[2], sizes[3], sizes[4], worst, bound);
        boolean all = true;
        for (int c : sizes) {
            all &= c > 500;
        }
        check(all, name + ": not every size was tried");
        check(worst <= bound, name + ": a step is not continuous");
        check(exact, name + ": a block of 240 changed");
        done(name);

        // Coarse drops in steady play, through next() and render() as the
        // player calls them: a low point far above is dropped at once.
        long[] clock = {0};
        lv = started(480, clock);
        int far = lv.cushion + lv.high() + 3000;
        double most = 0, drift = amp * w + 2;
        int prevL = Integer.MIN_VALUE, drops = 0;
        for (int b = 0; b < 2000; b++) {
            long t0 = clock[0];
            clock[0] += Level.BLOCK;
            lv.next(b % 400 < 300 ? lv.cushion : far, 0, (int) ((clock[0] / 960 - t0 / 960) * 960), Level.BLOCK, 0, Level.BLOCK);
            drops += lv.skip > 0 ? 1 : 0;
            sine(in, b, amp, w);
            int n = lv.render(in, Level.BLOCK, out);
            for (int j = 0; j < n; j++) {
                if (prevL != Integer.MIN_VALUE) {
                    most = Math.max(most, Math.abs(out[2 * j] - prevL));
                }
                prevL = out[2 * j];
            }
        }
        double fadeBound = drift + 2 * amp / (Level.FADE + 1);
        name = String.format("coarse drops crossfade: %d drops, the largest step from frame to frame %.0f (the sine's %.0f, bound %.0f)", lv.drops, most, drift, fadeBound);
        check(lv.drops >= 3 && most <= fadeBound, name);
        done(name);

        // Drops of every kind of size, among them ones that leave 1, 2 or 17
        // frames in the block where they end (the crossfade carries on into
        // the next block; 0.5.5 stopped it there, a jump of 5235 against the
        // sine's 576 when one frame was left), with and without fine steps
        // after them.
        double worstDrop = 0;
        int worstD = 0;
        for (int d : new int[] {1, 2, 5, 17, 100, 223, 238, 239, 240, 241, 463, 478, 479, 1439, 5000, 6000}) {
            for (boolean fine : new boolean[] {false, true}) {
                Level f = Level.make(false, new Level.Settings(), 14400, 2400);
                int debt = 0, prev = Integer.MIN_VALUE;
                for (int b = 0; b < 80; b++) {
                    sine(in, b, amp, w);
                    int skip = 0;
                    if (b == 20) {
                        skip = Math.min(d, Level.BLOCK);
                        debt = d - skip;
                        startDrop(f);
                    } else if (debt > 0) {
                        skip = Math.min(debt, Level.BLOCK);
                        debt -= skip;
                    }
                    f.skip = skip;
                    f.out = Level.BLOCK - skip + (skip == 0 && fine && b % 2 == 0 ? (b % 4 == 0 ? 1 : -1) : 0);
                    int n = f.render(in, Level.BLOCK, out);
                    for (int j = 0; j < n; j++) {
                        if (prev != Integer.MIN_VALUE && Math.abs(out[2 * j] - prev) > worstDrop) {
                            worstDrop = Math.abs(out[2 * j] - prev);
                            worstD = d;
                        }
                        prev = out[2 * j];
                    }
                }
            }
        }
        name = String.format("drops of 1 to 6000 frames crossfade whole: the largest step from frame to frame %.0f (at a drop of %d; bound %.0f)", worstDrop, worstD, fadeBound);
        check(worstDrop <= fadeBound, name);
        done(name);

        // Drops in blocks back to back, each leaving some frames of its
        // block (1 and 1; 1, 2, 1; 17 and 17; 239 and 1; 100, 100, 100; one
        // leaving 1, then a whole block): a drop that begins while a
        // crossfade runs fades from that crossfade (0.5.6: a step of 9459).
        double worstBack = 0;
        String worstCase = "";
        for (int[] left : new int[][] {{1, 1}, {1, 2, 1}, {17, 17}, {239, 1}, {100, 100, 100}, {1, 0}, {5, 5, 5, 5, 5}}) {
            Level f = Level.make(false, new Level.Settings(), 14400, 2400);
            int prev = Integer.MIN_VALUE;
            for (int b = 0; b < 60; b++) {
                sine(in, b, amp, w);
                int skip = 0;
                if (b >= 20 && b < 20 + left.length) {
                    skip = Level.BLOCK - left[b - 20];
                    startDrop(f);
                }
                f.skip = skip;
                f.out = Level.BLOCK - skip;
                int n = f.render(in, Level.BLOCK, out);
                for (int j = 0; j < n; j++) {
                    if (prev != Integer.MIN_VALUE && Math.abs(out[2 * j] - prev) > worstBack) {
                        worstBack = Math.abs(out[2 * j] - prev);
                        worstCase = java.util.Arrays.toString(left);
                    }
                    prev = out[2 * j];
                }
            }
        }
        name = String.format("drops back to back crossfade from the running crossfade: the largest step from frame to frame %.0f (at %s; bound %.0f)", worstBack, worstCase, fadeBound);
        check(worstBack <= fadeBound, name);
        done(name);
    }

    // startDrop makes lv's next render begin a coarse drop, as drop() does.
    static void startDrop(Level lv) {
        try {
            java.lang.reflect.Field f = Level.class.getDeclaredField("fadeNext");
            f.setAccessible(true);
            f.setBoolean(lv, true);
        } catch (ReflectiveOperationException e) {
            throw new AssertionError(e);
        }
    }

    static void sine(short[] in, int b, double amp, double w) {
        for (int i = 0; i < Level.BLOCK; i++) {
            double x = b * Level.BLOCK + i;
            in[2 * i] = (short) Math.round(amp * Math.sin(w * x));
            in[2 * i + 1] = (short) Math.round(amp * Math.cos(w * x));
        }
    }

    static void settings() {
        Level.Settings d = new Level.Settings();
        Level f = Level.make(true, d, 6240, Level.startFor(true, d));
        check(Level.CATCH_LINE == Level.frames(120) && Level.FADE == Level.BLOCK && Level.CATCH_PER_5_BLOCKS == 12, "the run-off: line " + Level.CATCH_LINE + ", fade " + Level.FADE + ", per 5 blocks " + Level.CATCH_PER_5_BLOCKS);
        check(f.cushion == 288 && f.band == 48 && f.step == 192 && f.cushionMax == 1920 && f.high() == 1920 && f.fill(false) == 480,
            "fast defaults: " + f.cushion + " " + f.band + " " + f.step + " " + f.cushionMax + " " + f.high() + " " + f.fill(false));
        Level n = Level.make(false, d, 6240, Level.startFor(false, d));
        check(n.cushion == 480 && n.band == 96 && n.step == 1920 && n.high() == 3840 && n.fill(false) == 2400,
            "ordinary defaults: " + n.cushion + " " + n.band + " " + n.step + " " + n.high() + " " + n.fill(false));
        // Before Android 12 a track starts only when full: a start fills it.
        Level old = Level.make(false, d, 6240, 0);
        check(old.fill(true) == 6240 - Level.BLOCK && old.fill(false) == 2400, "full-buffer start: " + old.fill(true) + " " + old.fill(false));
        // Given values win, within the buffer.
        d.cushionMs = 20;
        d.cushionMaxMs = 500;
        d.highMs = 25;
        Level g = Level.make(false, d, 6240, 1000);
        check(g.cushion == 960 && g.cushionMax == 6240 - 1920 - 2 * Level.BLOCK && g.high() == 1200, "given: " + g.cushion + " " + g.cushionMax + " " + g.high());
        done("settings and their limits");
    }

    // The head: carried past the 32-bit wrap, a backward step ignored (it
    // would read as about 4.29 billion frames and leave the level at 0 for
    // good), and a head that stands still for 3 s while sound waits noticed;
    // one that stands still because nothing waits (a pause) is not.
    static void head() {
        Level lv = Level.make(false, new Level.Settings(), 6240, 2400);
        long written = 400000;
        // The counter starts near the top and wraps: followed across.
        lv.head((int) 0xfffff000L, written, 0);
        long h = lv.head(0x100, written, 0);
        check(h == 0x100, "wrap: " + h);
        // A reading a little behind (noise) is no move, and nothing is lost:
        // the next reading counts in full.
        h = lv.head(4096, written, 0);
        long back = lv.head(4096 - 30, written, 0);
        long on = lv.head(4096 + 500, written, 0);
        check(back == 4096 && on == 4096 + 500 && lv.glitches == 0, "a step back of 30 frames: " + back + ", then " + on);
        // A blip ahead, on a head that moves 192 frames every 4 ms read every
        // 5 ms: the head holds at the blip until the real one passes it, and
        // is the real one from then on; the check finds nothing to make good.
        Level bl = Level.make(true, new Level.Settings(), 14400, 480);
        long t = 0, real = 0, blip = -1, held = -1, healed = -1;
        boolean late = true;
        for (int i = 0; i < 400; i++, t += 240) {
            real = t / 192 * 192;
            int reading = (int) (i == 200 ? real + 333 : real);
            long hd = bl.head(reading, real + 2000, i == 0 ? 0 : 240);
            if (i == 200) {
                blip = hd;
            } else if (i == 201) {
                held = hd;
            } else if (i == 205) {
                healed = hd;
            }
            late &= i <= 205 || hd == real;
        }
        check(blip == 48000 + 333 && held == blip && healed == 49152 && late && bl.shifts == 0,
            "a blip of 333 frames: " + blip + " " + held + " " + healed + ", the real head after it " + late + ", shifts " + bl.shifts);
        lv = Level.make(false, new Level.Settings(), 6240, 2400);
        lv.head(96000, written, 0);
        // A single reading past what was written, or back by more than the
        // buffer, is ignored; from the third in a row (a counter reset) the
        // head is re-anchored at its own value plus the time since the last
        // good reading, then followed.
        lv.head(100000, written, 0);
        long jump = lv.head(100000 + 1000000, written, 240);
        long next = lv.head(100480, written, 240);
        check(jump == 100000 && next == 100480 && lv.glitches == 1, "a jump past what was written: " + jump + ", then " + next);
        long r1 = lv.head(0, written, 240);
        long r2 = lv.head(240, written, 240);
        long r3 = lv.head(480, written, 240);
        long after = lv.head(720, written, 240);
        check(r1 == 100480 && r2 == 100480 && r3 == 100480 + 720 && after == 100480 + 960 && lv.glitches == 4,
            "a reset of the counter: " + r1 + " " + r2 + " " + r3 + ", then " + after);
        // Never past what was written.
        Level w = Level.make(false, new Level.Settings(), 6240, 2400);
        long capped = w.head(5000, 4000, 0);
        check(capped <= 4000 && w.glitches == 1, "a reading past what was written: " + capped);

        Level s = Level.make(false, new Level.Settings(), 6240, 2400);
        for (int b = 0; b < 200 * 4; b++) { // 4 s: the head moves every 4 blocks, sound waits
            s.next(2000, 0, b % 4 == 0 ? 960 : 0, Level.BLOCK, 0, Level.BLOCK);
        }
        check(!s.stalled(), "a moving head counted as stalled");
        for (int b = 0; b < 200 * 3 + 1; b++) {
            s.next(2000, 0, 0, Level.BLOCK, 0, Level.BLOCK);
        }
        check(s.stalled(), "a head that stood still for 3 s with sound waiting not noticed");
        Level p = Level.make(false, new Level.Settings(), 6240, 2400);
        p.next(0, 0, 0, 0, 0, Level.BLOCK);
        p.next(0, 0, 0, Level.RATE * 10, 0, Level.BLOCK); // 10 s without input, nothing waited
        p.next(2400, 0, 0, Level.BLOCK, 0, Level.BLOCK);
        check(!p.stalled(), "a pause counted as a stalled head");
        done("the head: wrap, steps back, a blip, a reset, a jump, standing still");
    }

    public static void main(String[] args) {
        settings();
        head();
        continuity();
        gates();
        // Model B is how Android's ordinary mixer behaves (seen on the test
        // phone: it leaves a part-filled period waiting, which ended 0.5.2's
        // player 3 s into a pause); every scenario runs in it, and the main
        // ones once more in Model A.
        MODEL_B = true;
        for (Path p : PATHS) {
            selfTest(p);
            resume(p);
            clock(p, 100);
            clock(p, -100);
            late(p, 0);
            late(p, 100);
            late(p, -100);
            pause(p);
            longPauses(p);
            burst(p);
            lost(p);
            lumpy(p);
            decay(p);
            rare(p);
            flood(p);
            noisy(p);
            for (long back : new long[] {480, 4800, 14000}) {
                stepBack(p, back, 30);
            }
            stepBack(p, -1, 0.25);
        }
        resetSettles();
        // Draws where the re-anchor lands a step ahead (an edge late), on the
        // 20 ms path: whole steps back, then exact.
        stepBack(PRIMARY, 480, 30, 32);
        stepBack(PRIMARY, 4800, 30, 63);
        jitter(FAST, 6);
        jitter(FAST, 10);
        TWO_STEP = true;
        for (Path p : PATHS) {
            selfTest(p);
            resume(p);
        }
        TWO_STEP = false;
        for (Path p : PATHS) {
            startCost(p);
            oldStart(p);
        }
        MODEL_B = false;
        for (Path p : new Path[] {PRIMARY, DEEP}) {
            selfTest(p);
            resume(p);
            late(p, 0);
            pause(p);
            longPauses(p);
            lumpy(p);
        }
        System.out.println(failures == 0 ? "PASS" : failures + " FAILED");
        System.exit(failures == 0 ? 0 : 1);
    }
}
