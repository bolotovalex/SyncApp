namespace PersonalDrive.Sync;

public enum SyncTrigger { OnChange, Scheduled, Manual }

public enum RunSignal { LocalChange, ServerHint, PeriodicCheck, SyncNow }

public sealed record JobSchedule
{
    private JobSchedule(SyncTrigger trigger, TimeSpan? interval = null, TimeOnly? dailyTime = null)
    {
        Trigger = trigger;
        Interval = interval;
        DailyTime = dailyTime;
    }

    public SyncTrigger Trigger { get; }
    public TimeSpan? Interval { get; }
    public TimeOnly? DailyTime { get; }

    public static JobSchedule OnChange { get; } = new(SyncTrigger.OnChange);
    public static JobSchedule Manual { get; } = new(SyncTrigger.Manual);

    public static JobSchedule EveryMinutes(int minutes)
    {
        ArgumentOutOfRangeException.ThrowIfNegativeOrZero(minutes);
        return new(SyncTrigger.Scheduled, interval: TimeSpan.FromMinutes(minutes));
    }

    public static JobSchedule DailyAt(TimeOnly time) => new(SyncTrigger.Scheduled, dailyTime: time);
}

public sealed record ScheduleProgress(bool Paused, DateTimeOffset? IntervalOccurrence, DateOnly? DailyOccurrence);

public sealed class JobScheduler(SqliteSyncState state, TimeProvider clock)
{
    private readonly System.Collections.Concurrent.ConcurrentDictionary<Guid, byte> running = new();

    public async Task<bool> TryRunAsync(Guid jobId, JobSchedule schedule, DateTimeOffset enabledAt,
        RunSignal signal, Func<CancellationToken, Task> synchronize, CancellationToken cancellationToken = default)
    {
        if (!running.TryAdd(jobId, 0))
            return false;
        try
        {
            cancellationToken.ThrowIfCancellationRequested();
            var progress = state.ReadScheduleProgress(jobId);
            if (progress.Paused)
                return false;
            var occurrence = signal == RunSignal.PeriodicCheck && schedule.Trigger == SyncTrigger.Scheduled
                ? NextDue(schedule, enabledAt, progress, clock.GetUtcNow(), clock.LocalTimeZone)
                : null;
            var change = schedule.Trigger == SyncTrigger.OnChange &&
                signal is RunSignal.LocalChange or RunSignal.ServerHint or RunSignal.PeriodicCheck;
            if (signal != RunSignal.SyncNow && !change && occurrence is null)
                return false;

            await synchronize(cancellationToken).ConfigureAwait(false);
            if (occurrence is not null)
                state.CompleteScheduleOccurrence(jobId, occurrence.IntervalOccurrence, occurrence.DailyOccurrence);
            return true;
        }
        finally
        {
            running.TryRemove(jobId, out _);
        }
    }

    private static ScheduleProgress? NextDue(JobSchedule schedule, DateTimeOffset enabledAt, ScheduleProgress progress,
        DateTimeOffset now, TimeZoneInfo zone)
    {
        if (now < enabledAt)
            return null;
        if (schedule.Interval is { } interval)
        {
            var elapsed = (now - enabledAt).Ticks / interval.Ticks;
            var latest = enabledAt.AddTicks(elapsed * interval.Ticks);
            return elapsed > 0 && (progress.IntervalOccurrence is null || latest > progress.IntervalOccurrence)
                ? new(false, latest, null) : null;
        }

        var localNow = TimeZoneInfo.ConvertTime(now, zone);
        var date = DateOnly.FromDateTime(localNow.DateTime);
        var time = schedule.DailyTime!.Value;
        var due = ResolveDaily(date, time, zone);
        if (due > now)
        {
            date = date.AddDays(-1);
            due = ResolveDaily(date, time, zone);
        }
        return due >= enabledAt && (progress.DailyOccurrence is null || date > progress.DailyOccurrence)
            ? new(false, null, date) : null;
    }

    private static DateTimeOffset ResolveDaily(DateOnly date, TimeOnly time, TimeZoneInfo zone)
    {
        var local = date.ToDateTime(time);
        while (zone.IsInvalidTime(local))
            local = local.AddMinutes(1);
        var offset = zone.IsAmbiguousTime(local) ? zone.GetAmbiguousTimeOffsets(local).Max() : zone.GetUtcOffset(local);
        return new(local, offset);
    }
}
