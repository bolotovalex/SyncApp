using Microsoft.VisualStudio.TestTools.UnitTesting;

namespace PersonalDrive.Sync.Tests;

[TestClass]
public sealed class JobSchedulerTests
{
    [TestMethod]
    public async Task IntervalCoalescesMissedRunsAndPersistsPauseAndCompletion()
    {
        var root = Directory.CreateTempSubdirectory("personal-drive-schedule-");
        var database = Path.Combine(root.FullName, "state.sqlite");
        try
        {
            var state = new SqliteSyncState(database);
            var job = Guid.NewGuid();
            state.RegisterJob(new(job, "server", "team", "", root.FullName));
            var enabled = new DateTimeOffset(2026, 12, 7, 0, 0, 0, TimeSpan.Zero);
            var clock = new TestClock(enabled.AddMinutes(35));
            var schedule = JobSchedule.EveryMinutes(10);
            var scheduler = new JobScheduler(state, clock);
            var calls = 0;
            Task Run(CancellationToken _) { calls++; return Task.CompletedTask; }
            Assert.IsFalse(await scheduler.TryRunAsync(job, schedule, enabled, RunSignal.ServerHint, Run));
            state.SetPaused(job, true);
            Assert.IsFalse(await scheduler.TryRunAsync(job, schedule, enabled, RunSignal.SyncNow, Run));
            state = new SqliteSyncState(database);
            Assert.IsTrue(state.ReadScheduleProgress(job).Paused);
            state.SetPaused(job, false);
            scheduler = new(state, clock);
            Assert.IsTrue(await scheduler.TryRunAsync(job, schedule, enabled, RunSignal.PeriodicCheck, Run));
            Assert.AreEqual(enabled.AddMinutes(30), state.ReadScheduleProgress(job).IntervalOccurrence);
            scheduler = new(new SqliteSyncState(database), clock);
            Assert.IsFalse(await scheduler.TryRunAsync(job, schedule, enabled, RunSignal.PeriodicCheck, Run));
            Assert.IsFalse(await scheduler.TryRunAsync(job, JobSchedule.Manual, enabled, RunSignal.LocalChange, Run));
            Assert.IsTrue(await scheduler.TryRunAsync(job, JobSchedule.Manual, enabled, RunSignal.SyncNow, Run));
            Assert.IsTrue(await scheduler.TryRunAsync(job, JobSchedule.OnChange, enabled, RunSignal.LocalChange, Run));
            Assert.AreEqual(3, calls);
        }
        finally { root.Delete(recursive: true); }
    }

    [TestMethod]
    public async Task DailyRunsOncePerLocalDateAcrossClockRollback()
    {
        var root = Directory.CreateTempSubdirectory("personal-drive-daily-");
        try
        {
            var state = new SqliteSyncState(Path.Combine(root.FullName, "state.sqlite"));
            var job = Guid.NewGuid();
            state.RegisterJob(new(job, "server", "team", "", root.FullName));
            var enabled = new DateTimeOffset(2026, 12, 1, 0, 0, 0, TimeSpan.Zero);
            var clock = new TestClock(enabled.AddDays(6).AddHours(7));
            var scheduler = new JobScheduler(state, clock);
            var schedule = JobSchedule.DailyAt(new(8, 0));
            static Task Run(CancellationToken _) => Task.CompletedTask;
            Assert.IsTrue(await scheduler.TryRunAsync(job, schedule, enabled, RunSignal.PeriodicCheck, Run));
            Assert.AreEqual(new DateOnly(2026, 12, 6), state.ReadScheduleProgress(job).DailyOccurrence);
            clock.Now = clock.Now.AddHours(2);
            Assert.IsTrue(await scheduler.TryRunAsync(job, schedule, enabled, RunSignal.PeriodicCheck, Run));
            clock.Now = clock.Now.AddHours(-2);
            Assert.IsFalse(await scheduler.TryRunAsync(job, schedule, enabled, RunSignal.PeriodicCheck, Run));
            Assert.AreEqual(new DateOnly(2026, 12, 7), state.ReadScheduleProgress(job).DailyOccurrence);
        }
        finally { root.Delete(recursive: true); }
    }

    private sealed class TestClock(DateTimeOffset now) : TimeProvider
    {
        public DateTimeOffset Now { get; set; } = now;
        public override DateTimeOffset GetUtcNow() => Now;
        public override TimeZoneInfo LocalTimeZone => TimeZoneInfo.Utc;
    }
}
