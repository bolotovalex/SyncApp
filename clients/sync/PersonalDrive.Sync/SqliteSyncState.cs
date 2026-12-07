using Microsoft.Data.Sqlite;

namespace PersonalDrive.Sync;

public sealed class SqliteSyncState
{
    private readonly string connectionString;

    public SqliteSyncState(string databasePath)
    {
        ArgumentException.ThrowIfNullOrWhiteSpace(databasePath);
        connectionString = new SqliteConnectionStringBuilder
        {
            DataSource = Path.GetFullPath(databasePath),
            ForeignKeys = true,
            DefaultTimeout = 5,
            Pooling = false,
        }.ToString();

        using var connection = Open();
        using var wal = Command(connection, null, "PRAGMA journal_mode=WAL");
        if (!string.Equals(wal.ExecuteScalar() as string, "wal", StringComparison.OrdinalIgnoreCase))
            throw new InvalidOperationException("The state database requires SQLite WAL.");

        using var transaction = connection.BeginTransaction();
        using var version = Command(connection, transaction, "PRAGMA user_version");
        switch ((long)version.ExecuteScalar()!)
        {
            case 0:
                using (var schema = Command(connection, transaction, """
                    CREATE TABLE jobs (
                        id TEXT PRIMARY KEY, server_id TEXT NOT NULL, resource TEXT NOT NULL,
                        remote_root TEXT NOT NULL, local_root TEXT NOT NULL,
                        generation INTEGER NOT NULL DEFAULT 0, journal_cursor TEXT
                    );
                    CREATE TABLE baselines (
                        job_id TEXT NOT NULL REFERENCES jobs(id), path TEXT NOT NULL,
                        local_fingerprint TEXT, remote_revision TEXT, PRIMARY KEY(job_id, path)
                    );
                    CREATE TABLE operation_queue (
                        position INTEGER PRIMARY KEY AUTOINCREMENT, job_id TEXT NOT NULL REFERENCES jobs(id),
                        operation_id TEXT NOT NULL, kind INTEGER NOT NULL, path TEXT NOT NULL,
                        remote_revision TEXT, local_fingerprint TEXT, UNIQUE(job_id, operation_id)
                    );
                    CREATE INDEX operation_queue_job_position ON operation_queue(job_id, position);
                    PRAGMA user_version=1;
                    """))
                    schema.ExecuteNonQuery();
                goto case 1;
            case 1:
                using (var schema = Command(connection, transaction, """
                    ALTER TABLE jobs ADD COLUMN paused INTEGER NOT NULL DEFAULT 0;
                    ALTER TABLE jobs ADD COLUMN interval_occurrence INTEGER;
                    ALTER TABLE jobs ADD COLUMN daily_occurrence INTEGER;
                    PRAGMA user_version=2;
                    """))
                    schema.ExecuteNonQuery();
                goto case 2;
            case 2:
                using (var schema = Command(connection, transaction, """
                    ALTER TABLE jobs ADD COLUMN root_identity TEXT;
                    PRAGMA user_version=3;
                    """))
                    schema.ExecuteNonQuery();
                goto case 3;
            case 3:
                using (var schema = Command(connection, transaction, """
                    ALTER TABLE jobs ADD COLUMN remote_cache_ready INTEGER NOT NULL DEFAULT 0;
                    CREATE TABLE remote_cache (
                        job_id TEXT NOT NULL REFERENCES jobs(id), path TEXT NOT NULL, revision TEXT NOT NULL,
                        directory INTEGER NOT NULL, digest TEXT, size INTEGER, stale INTEGER NOT NULL,
                        PRIMARY KEY(job_id, path)
                    );
                    PRAGMA user_version=4;
                    """))
                    schema.ExecuteNonQuery();
                goto case 4;
            case 4:
                using (var schema = Command(connection, transaction, """
                    CREATE TABLE pending_conflicts (
                        job_id TEXT NOT NULL REFERENCES jobs(id), path TEXT NOT NULL, state TEXT NOT NULL,
                        PRIMARY KEY(job_id,path)
                    );
                    PRAGMA user_version=5;
                    """))
                    schema.ExecuteNonQuery();
                goto case 5;
            case 5:
                using (var schema = Command(connection, transaction, """
                    ALTER TABLE operation_queue ADD COLUMN destination_path TEXT;
                    PRAGMA user_version=6;
                    """))
                    schema.ExecuteNonQuery();
                goto case 6;
            case 6:
                using (var schema = Command(connection, transaction, """
                    ALTER TABLE operation_queue ADD COLUMN tree_manifest TEXT;
                    PRAGMA user_version=7;
                    """))
                    schema.ExecuteNonQuery();
                goto case 7;
            case 7:
                using (var schema = Command(connection, transaction, """
                    ALTER TABLE operation_queue ADD COLUMN needs_review INTEGER NOT NULL DEFAULT 0;
                    PRAGMA user_version=8;
                    """))
                    schema.ExecuteNonQuery();
                break;
            case 8:
                break;
            default:
                throw new InvalidOperationException("Unsupported synchronization database version.");
        }
        transaction.Commit();
    }

    public void RegisterJob(JobIdentity job) => RegisterJob(job, null);

    public DirectoryIdentity RegisterValidatedJob(JobIdentity job, SyncRootValidator validator) =>
        RegisterJob(job, validator) ?? throw new InvalidOperationException("The job root could not be established.");

    private DirectoryIdentity? RegisterJob(JobIdentity job, SyncRootValidator? validator)
    {
        ArgumentOutOfRangeException.ThrowIfEqual(job.Id, Guid.Empty);
        ArgumentException.ThrowIfNullOrWhiteSpace(job.ServerId);
        ArgumentException.ThrowIfNullOrWhiteSpace(job.Resource);
        ArgumentException.ThrowIfNullOrWhiteSpace(job.LocalRoot);
        using var connection = Open();
        using var transaction = connection.BeginTransaction();
        var identity = validator?.Validate(job, ReadJobs(connection, transaction));
        var root = identity is null ? null : System.Text.Json.JsonSerializer.Serialize(identity);
        using var command = Command(connection, transaction, """
            INSERT INTO jobs(id, server_id, resource, remote_root, local_root, root_identity)
                VALUES ($job, $server, $resource, $remote, $local, $root)
            ON CONFLICT(id) DO UPDATE SET root_identity=COALESCE(root_identity, excluded.root_identity)
                WHERE server_id=excluded.server_id AND resource=excluded.resource
                    AND remote_root=excluded.remote_root AND local_root=excluded.local_root
                    AND (root_identity IS NULL OR excluded.root_identity IS NULL OR root_identity=excluded.root_identity)
            """, ("$job", Key(job.Id)), ("$server", job.ServerId), ("$resource", job.Resource),
            ("$remote", job.RemoteRoot), ("$local", job.LocalRoot), ("$root", root));
        if (command.ExecuteNonQuery() != 1)
            throw new InvalidOperationException("The existing job belongs to a different folder pair or local root identity.");
        transaction.Commit();
        return identity;
    }

    public JobCheckpoint ReadCheckpoint(Guid jobId)
    {
        using var connection = Open();
        using var command = Command(connection, null,
            "SELECT generation, journal_cursor FROM jobs WHERE id=$job", ("$job", Key(jobId)));
        using var reader = command.ExecuteReader();
        if (!reader.Read())
            throw new InvalidOperationException("The synchronization job has not been registered.");
        return new(reader.GetInt64(0), OptionalString(reader, 1));
    }

    private static IReadOnlyList<JobIdentity> ReadJobs(SqliteConnection connection, SqliteTransaction transaction)
    {
        using var command = Command(connection, transaction,
            "SELECT id, server_id, resource, remote_root, local_root FROM jobs ORDER BY id");
        using var reader = command.ExecuteReader();
        var jobs = new List<JobIdentity>();
        while (reader.Read())
            jobs.Add(new(Guid.ParseExact(reader.GetString(0), "N"), reader.GetString(1), reader.GetString(2),
                reader.GetString(3), reader.GetString(4)));
        return jobs;
    }

    public ScheduleProgress ReadScheduleProgress(Guid jobId)
    {
        using var connection = Open();
        using var command = Command(connection, null,
            "SELECT paused, interval_occurrence, daily_occurrence FROM jobs WHERE id=$job", ("$job", Key(jobId)));
        using var reader = command.ExecuteReader();
        if (!reader.Read())
            throw new InvalidOperationException("The synchronization job has not been registered.");
        return new(reader.GetBoolean(0),
            reader.IsDBNull(1) ? null : new DateTimeOffset(reader.GetInt64(1), TimeSpan.Zero),
            reader.IsDBNull(2) ? null : DateOnly.FromDayNumber(reader.GetInt32(2)));
    }

    public void SetPaused(Guid jobId, bool paused)
    {
        using var connection = Open();
        using var command = Command(connection, null,
            "UPDATE jobs SET paused=$paused WHERE id=$job", ("$job", Key(jobId)), ("$paused", paused));
        if (command.ExecuteNonQuery() != 1)
            throw new InvalidOperationException("The synchronization job has not been registered.");
    }

    internal void CompleteScheduleOccurrence(Guid jobId, DateTimeOffset? interval, DateOnly? daily)
    {
        using var connection = Open();
        using var command = Command(connection, null, """
            UPDATE jobs SET
                interval_occurrence=MAX(COALESCE(interval_occurrence, $interval), COALESCE($interval, interval_occurrence)),
                daily_occurrence=MAX(COALESCE(daily_occurrence, $daily), COALESCE($daily, daily_occurrence))
            WHERE id=$job
            """, ("$job", Key(jobId)), ("$interval", interval?.UtcTicks), ("$daily", daily?.DayNumber));
        command.ExecuteNonQuery();
    }

    public IReadOnlyList<QueuedOperation> ReadQueue(Guid jobId, int limit = 100)
    {
        ArgumentOutOfRangeException.ThrowIfNegativeOrZero(limit);
        using var connection = Open();
        using var command = Command(connection, null, """
            SELECT operation_id, kind, path, remote_revision, local_fingerprint, destination_path, tree_manifest, needs_review
                FROM operation_queue WHERE job_id=$job ORDER BY position LIMIT $limit
            """, ("$job", Key(jobId)), ("$limit", limit));
        using var reader = command.ExecuteReader();
        var result = new List<QueuedOperation>();
        while (reader.Read())
            result.Add(new(Guid.ParseExact(reader.GetString(0), "N"), (SyncOperationKind)reader.GetInt32(1),
                reader.GetString(2), OptionalString(reader, 3), OptionalString(reader, 4), OptionalString(reader, 5), OptionalString(reader, 6),
                reader.GetBoolean(7)));
        return result;
    }

    public IReadOnlyList<FileBaseline> ReadBaselines(Guid jobId)
    {
        using var connection = Open();
        using var command = Command(connection, null, """
            SELECT path, local_fingerprint, remote_revision FROM baselines WHERE job_id=$job ORDER BY path
            """, ("$job", Key(jobId)));
        using var reader = command.ExecuteReader();
        var result = new List<FileBaseline>();
        while (reader.Read())
            result.Add(new(reader.GetString(0), OptionalString(reader, 1), OptionalString(reader, 2)));
        return result;
    }

    public bool TryQueueBatch(Guid jobId, JobCheckpoint expected, string? cursor,
        IReadOnlyList<QueuedOperation> operations, IReadOnlyList<FileBaseline>? converged = null) =>
        TrySavePlanningBatch(jobId, expected, cursor, operations, converged, null, null);

    internal bool TrySavePlanningBatch(Guid jobId, JobCheckpoint expected, string? cursor,
        IReadOnlyList<QueuedOperation> operations, IReadOnlyList<FileBaseline>? converged,
        IReadOnlyList<SnapshotEntry>? remote, IReadOnlyList<SyncConflict>? conflicts,
        IReadOnlyList<Guid>? review = null)
    {
        using var connection = Open();
        using var transaction = connection.BeginTransaction();
        using var advance = Command(connection, transaction, """
            UPDATE jobs SET journal_cursor=$cursor, generation=generation+1,
                remote_cache_ready=CASE WHEN $remote THEN 1 WHEN journal_cursor IS $cursor THEN remote_cache_ready ELSE 0 END
                WHERE id=$job AND generation=$generation AND journal_cursor IS $previous
            """, ("$job", Key(jobId)), ("$generation", expected.Generation), ("$previous", expected.JournalCursor),
            ("$cursor", cursor), ("$remote", remote is not null));
        if (advance.ExecuteNonQuery() != 1)
            return false;

        if (review is not null)
        {
            foreach (var id in review)
            {
                using var hold = Command(connection, transaction, """
                    UPDATE operation_queue SET needs_review=1 WHERE job_id=$job AND operation_id=$operation
                    """, ("$job", Key(jobId)), ("$operation", Key(id)));
                hold.ExecuteNonQuery();
            }
        }

        foreach (var operation in operations)
        {
            ArgumentOutOfRangeException.ThrowIfEqual(operation.Id, Guid.Empty);
            if (!Enum.IsDefined(operation.Kind))
                throw new ArgumentOutOfRangeException(nameof(operations), "Unknown synchronization operation.");
            ArgumentException.ThrowIfNullOrWhiteSpace(operation.Path);
            WriteOperation(connection, transaction, jobId, operation);
        }
        if (converged is not null)
        {
            foreach (var baseline in converged)
                WriteBaseline(connection, transaction, jobId, baseline);
        }
        if (remote is not null)
        {
            using var clear = Command(connection, transaction, "DELETE FROM remote_cache WHERE job_id=$job", ("$job", Key(jobId)));
            clear.ExecuteNonQuery();
            foreach (var entry in remote)
            {
                using var insert = Command(connection, transaction, """
                    INSERT INTO remote_cache(job_id,path,revision,directory,digest,size,stale)
                    VALUES($job,$path,$revision,$directory,$digest,$size,$stale)
                    """, ("$job", Key(jobId)), ("$path", entry.Path), ("$revision", entry.Revision),
                    ("$directory", entry.Directory), ("$digest", entry.Digest), ("$size", entry.Size), ("$stale", entry.RevisionStale));
                insert.ExecuteNonQuery();
            }
        }
        if (conflicts is not null)
        {
            using var clear = Command(connection, transaction,
                "DELETE FROM pending_conflicts WHERE job_id=$job", ("$job", Key(jobId)));
            clear.ExecuteNonQuery();
            foreach (var conflict in conflicts)
            {
                using var insert = Command(connection, transaction, "INSERT INTO pending_conflicts VALUES($job,$path,$state)",
                    ("$job", Key(jobId)), ("$path", conflict.Path), ("$state", System.Text.Json.JsonSerializer.Serialize(conflict)));
                insert.ExecuteNonQuery();
            }
        }
        transaction.Commit();
        return true;
    }

    public IReadOnlyList<SyncConflict> ReadConflicts(Guid jobId)
    {
        using var connection = Open();
        using var command = Command(connection, null,
            "SELECT state FROM pending_conflicts WHERE job_id=$job ORDER BY path", ("$job", Key(jobId)));
        using var reader = command.ExecuteReader();
        var result = new List<SyncConflict>();
        while (reader.Read())
            result.Add(System.Text.Json.JsonSerializer.Deserialize<SyncConflict>(reader.GetString(0))!);
        return result;
    }

    public bool TryDiscardHeldOperation(Guid jobId, Guid operationId)
    {
        using var connection = Open();
        using var transaction = connection.BeginTransaction();
        using var remove = Command(connection, transaction, """
            DELETE FROM operation_queue WHERE job_id=$job AND operation_id=$operation AND needs_review=1
            """, ("$job", Key(jobId)), ("$operation", Key(operationId)));
        if (remove.ExecuteNonQuery() != 1)
            return false;
        using var update = Command(connection, transaction,
            "UPDATE jobs SET generation=generation+1 WHERE id=$job", ("$job", Key(jobId)));
        update.ExecuteNonQuery();
        transaction.Commit();
        return true;
    }

    internal void HoldOperation(Guid jobId, Guid operationId)
    {
        using var connection = Open();
        using var transaction = connection.BeginTransaction();
        using var hold = Command(connection, transaction, """
            UPDATE operation_queue SET needs_review=1 WHERE job_id=$job AND operation_id=$operation AND needs_review=0
            """, ("$job", Key(jobId)), ("$operation", Key(operationId)));
        if (hold.ExecuteNonQuery() != 0)
        {
            using var update = Command(connection, transaction,
                "UPDATE jobs SET generation=generation+1 WHERE id=$job", ("$job", Key(jobId)));
            update.ExecuteNonQuery();
        }
        transaction.Commit();
    }

    public bool TryResolveConflict(Guid jobId, SyncConflict conflict, ConflictChoice choice)
    {
        var operation = SyncPlanner.Choose(conflict, choice);
        using var connection = Open();
        using var transaction = connection.BeginTransaction();
        using var remove = Command(connection, transaction,
            "DELETE FROM pending_conflicts WHERE job_id=$job AND path=$path AND state=$state",
            ("$job", Key(jobId)), ("$path", conflict.Path), ("$state", System.Text.Json.JsonSerializer.Serialize(conflict)));
        if (remove.ExecuteNonQuery() != 1)
            return false;
        WriteOperation(connection, transaction, jobId, operation);
        using var update = Command(connection, transaction,
            "UPDATE jobs SET generation=generation+1 WHERE id=$job", ("$job", Key(jobId)));
        update.ExecuteNonQuery();
        transaction.Commit();
        return true;
    }

    private static void WriteOperation(SqliteConnection connection, SqliteTransaction transaction, Guid jobId,
        QueuedOperation operation)
    {
        using var insert = Command(connection, transaction, """
            INSERT INTO operation_queue(job_id, operation_id, kind, path, remote_revision, local_fingerprint, destination_path, tree_manifest)
                VALUES ($job, $operation, $kind, $path, $revision, $fingerprint, $destination, $tree)
            ON CONFLICT(job_id, operation_id) DO UPDATE SET operation_id=excluded.operation_id
                WHERE kind=excluded.kind AND path=excluded.path AND remote_revision IS excluded.remote_revision
                    AND local_fingerprint IS excluded.local_fingerprint AND destination_path IS excluded.destination_path
                    AND tree_manifest IS excluded.tree_manifest
            """, ("$job", Key(jobId)), ("$operation", Key(operation.Id)), ("$kind", (int)operation.Kind),
            ("$path", operation.Path), ("$revision", operation.RemoteRevision), ("$fingerprint", operation.LocalFingerprint),
            ("$destination", operation.DestinationPath), ("$tree", operation.TreeManifest));
        if (insert.ExecuteNonQuery() != 1)
            throw new InvalidOperationException("The operation identifier is already in use for different work.");
    }

    internal IReadOnlyList<SnapshotEntry>? ReadRemoteCache(Guid jobId, JobCheckpoint checkpoint)
    {
        using var connection = Open();
        using var transaction = connection.BeginTransaction(deferred: true);
        using var ready = Command(connection, transaction, """
            SELECT remote_cache_ready FROM jobs WHERE id=$job AND generation=$generation AND journal_cursor IS $cursor
            """, ("$job", Key(jobId)), ("$generation", checkpoint.Generation), ("$cursor", checkpoint.JournalCursor));
        if (ready.ExecuteScalar() is not long value || value == 0)
            return null;
        using var command = Command(connection, transaction, """
            SELECT path,revision,directory,digest,size,stale FROM remote_cache WHERE job_id=$job ORDER BY path
            """, ("$job", Key(jobId)));
        using var reader = command.ExecuteReader();
        var result = new List<SnapshotEntry>();
        while (reader.Read())
            result.Add(new(reader.GetString(0), reader.GetString(1), reader.GetBoolean(2), OptionalString(reader, 3),
                reader.IsDBNull(4) ? null : reader.GetInt64(4)) { RevisionStale = reader.GetBoolean(5) });
        return result;
    }

    public bool TryComplete(Guid jobId, Guid operationId, FileBaseline baseline) =>
        TryComplete(jobId, operationId, baseline, null);

    internal bool TryComplete(Guid jobId, Guid operationId, FileBaseline baseline, string? source, bool retiredTree = false)
    {
        using var connection = Open();
        using var transaction = connection.BeginTransaction();
        using var remove = Command(connection, transaction, """
            DELETE FROM operation_queue AS queued
                WHERE job_id=$job AND operation_id=$operation AND path=COALESCE($source,$path)
                    AND destination_path IS CASE WHEN $source IS NULL THEN NULL ELSE $path END
                    AND NOT EXISTS (SELECT 1 FROM operation_queue AS previous
                        WHERE previous.job_id=queued.job_id AND
                            (previous.path IN (queued.path,queued.destination_path) OR
                             previous.destination_path IN (queued.path,queued.destination_path))
                            AND previous.position<queued.position)
            """, ("$job", Key(jobId)), ("$operation", Key(operationId)), ("$path", baseline.Path), ("$source", source));
        if (remove.ExecuteNonQuery() != 1)
            return false;

        WriteBaseline(connection, transaction, jobId, baseline);
        if (source is not null)
            WriteBaseline(connection, transaction, jobId, new(source, null, null));
        if (retiredTree)
        {
            using var retire = Command(connection, transaction, """
                DELETE FROM baselines WHERE job_id=$job AND substr(path,1,length($prefix))=$prefix
                """, ("$job", Key(jobId)), ("$prefix", (source ?? baseline.Path) + "/"));
            retire.ExecuteNonQuery();
        }
        using var update = Command(connection, transaction,
            "UPDATE jobs SET generation=generation+1 WHERE id=$job", ("$job", Key(jobId)));
        update.ExecuteNonQuery();
        transaction.Commit();
        return true;
    }

    private static void WriteBaseline(SqliteConnection connection, SqliteTransaction transaction, Guid jobId, FileBaseline baseline)
    {
        ArgumentException.ThrowIfNullOrWhiteSpace(baseline.Path);
        using var update = Command(connection, transaction, """
            INSERT INTO baselines(job_id, path, local_fingerprint, remote_revision)
                VALUES ($job, $path, $fingerprint, $revision)
            ON CONFLICT(job_id, path) DO UPDATE SET
                local_fingerprint=excluded.local_fingerprint, remote_revision=excluded.remote_revision;
            """, ("$job", Key(jobId)), ("$path", baseline.Path), ("$fingerprint", baseline.LocalFingerprint),
            ("$revision", baseline.RemoteRevision));
        update.ExecuteNonQuery();
    }

    private SqliteConnection Open()
    {
        var connection = new SqliteConnection(connectionString);
        try
        {
            connection.Open();
            using var command = Command(connection, null, "PRAGMA synchronous=FULL");
            command.ExecuteNonQuery();
            return connection;
        }
        catch
        {
            connection.Dispose();
            throw;
        }
    }

    private static string Key(Guid value) => value.ToString("N");

    private static string? OptionalString(SqliteDataReader reader, int index) =>
        reader.IsDBNull(index) ? null : reader.GetString(index);

    private static SqliteCommand Command(SqliteConnection connection, SqliteTransaction? transaction,
        string sql, params (string Name, object? Value)[] parameters)
    {
        var command = connection.CreateCommand();
        command.Transaction = transaction;
        command.CommandText = sql;
        foreach (var (name, value) in parameters)
            command.Parameters.AddWithValue(name, value ?? DBNull.Value);
        return command;
    }
}
