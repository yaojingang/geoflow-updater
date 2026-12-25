<?php
// Fixed host entry point for a confirmed reopening. The restored database does not
// know what the site did after the recovery point, so every row that could send
// something out by itself is handed to a person. No business record is deleted.
declare(strict_types=1);

final class GeoFlowRecoveryReopen
{
    private const NOTE = '站点已从备份恢复，之前的发送结果未知。请先到渠道核对，确认未发布后再重试。';
    private const HANDOFF = 'publication.delivery_handoff';
    private const THEME_OPEN = ['queued', 'fetching', 'extracting', 'analyzing', 'generating', 'scanning', 'iterating'];

    /** Audited against Core 3.2.1 and 3.3.1. A schema without these columns is refused. */
    private const COLUMNS = [
        'tasks' => ['id', 'status', 'schedule_enabled', 'next_run_at', 'content_type', 'automation_version', 'topic_config_version', 'deleted_at', 'updated_at'],
        'task_runs' => ['id', 'status', 'finished_at', 'error_message', 'execution_lease_token'],
        'articles' => ['id', 'task_id', 'status', 'publication_intent', 'workflow_version', 'updated_at'],
        'article_distributions' => ['id', 'article_id', 'distribution_channel_id', 'status', 'attempt_count', 'last_attempt_at', 'next_retry_at', 'last_error_message', 'remote_meta', 'updated_at'],
        'distribution_logs' => ['id', 'event', 'level', 'context'],
        'hosted_site_profiles' => ['id', 'distribution_channel_id'],
        'hosted_site_article_assignments' => ['id', 'article_id', 'hosted_site_profile_id', 'status', 'reservation_expires_at', 'last_error_message', 'updated_at'],
        'hosted_site_allocation_requests' => ['id', 'article_id', 'hosted_site_article_assignment_id', 'status', 'next_attempt_at', 'last_error_code', 'last_error_message', 'workflow_fence', 'updated_at'],
        'manual_publications' => ['id', 'status'],
        'enterprise_knowledge_projects' => ['id', 'status', 'execution_lease_token', 'lease_expires_at', 'retryable_failure', 'updated_at'],
        'url_import_jobs' => ['id', 'status', 'execution_lease_token', 'lease_expires_at', 'retryable_failure', 'updated_at'],
        'topic_build_runs' => ['id', 'status', 'lease_token', 'lease_expires_at', 'finished_at', 'error', 'updated_at'],
        'site_theme_replications' => ['id', 'status', 'error_message', 'updated_at'],
        'ai_visibility_runs' => ['id', 'status', 'error_message', 'completed_at', 'updated_at'],
    ];

    public function __construct(private PDO $pdo, private string $prefix = '')
    {
        $pdo->setAttribute(PDO::ATTR_ERRMODE, PDO::ERRMODE_EXCEPTION);
    }

    public function inspect(string $epoch): array
    {
        $this->schema();
        $found = $this->find();

        return $this->report($epoch, $found, 'inspected');
    }

    /** One transaction holds everything, so a repeated call finds either all of it or nothing. */
    public function apply(string $epoch, string $expected): array
    {
        $this->schema();
        $this->pdo->beginTransaction();
        try {
            $found = $this->find(true);
            $report = $this->report($epoch, $found, 'applied');
            if ($report['total'] !== 0) {
                if (!hash_equals($expected, $report['rows_sha256'])) {
                    throw new RuntimeException('plan_changed');
                }
                $this->hold($found);
                if ($this->report($epoch, $this->find(), 'applied')['total'] !== 0) {
                    throw new RuntimeException('pending_work_remains');
                }
            }
            $this->pdo->commit();

            return $report;
        } catch (Throwable $error) {
            $this->pdo->rollBack();
            throw $error;
        }
    }

    private function schema(): void
    {
        foreach (self::COLUMNS as $table => $columns) {
            // Selecting no row still makes the database reject a missing column.
            $this->rows('SELECT '.implode(', ', $columns).' FROM '.$this->prefix.$table.' WHERE 1 = 0');
        }
    }

    /** @return array<string,list<array<string,mixed>>> */
    private function find(bool $lock = false): array
    {
        $p = $this->prefix;
        $lock = $lock && $this->pdo->getAttribute(PDO::ATTR_DRIVER_NAME) === 'pgsql' ? ' FOR UPDATE' : '';
        $articles = [];
        $deliveries = array_values(array_filter(
            $this->rows("SELECT id, article_id, status, attempt_count, last_attempt_at, remote_meta FROM {$p}article_distributions WHERE status IN ('queued', 'sending', 'cancelled') ORDER BY id{$lock}"),
            function (array $row) use (&$articles): bool {
                return $row['status'] !== 'cancelled' || $this->revivable($row, $articles);
            },
        ));

        return [
            'pause_tasks' => $this->rows("SELECT id, status, automation_version FROM {$p}tasks WHERE status = 'active' AND deleted_at IS NULL ORDER BY id{$lock}"),
            'cancel_task_runs' => $this->rows("SELECT id, status FROM {$p}task_runs WHERE status IN ('pending', 'running') ORDER BY id{$lock}"),
            'hold_articles' => $this->rows("SELECT id, status, workflow_version FROM {$p}articles WHERE publication_intent IN ('scheduled', 'immediate') ORDER BY id{$lock}"),
            'fail_deliveries' => $deliveries,
            'close_handoffs' => array_values(array_filter(
                $this->rows("SELECT id, context FROM {$p}distribution_logs WHERE event = ? ORDER BY id{$lock}", [self::HANDOFF]),
                fn (array $row): bool => ($this->decode($row['context'])['status'] ?? null) !== 'completed',
            )),
            // Core publishes an expired reservation again, whatever its delivery says. It only
            // completes the record of one that was delivered, so that one stays with Core.
            'release_site_reservations' => $this->rows("SELECT a.id, a.status FROM {$p}hosted_site_article_assignments a WHERE a.status = 'reserved' AND COALESCE((SELECT d.status FROM {$p}article_distributions d INNER JOIN {$p}hosted_site_profiles s ON s.distribution_channel_id = d.distribution_channel_id WHERE s.id = a.hosted_site_profile_id AND d.article_id = a.article_id ORDER BY d.id DESC LIMIT 1), '') <> 'synced' ORDER BY a.id{$lock}"),
            'hold_site_requests' => array_values(array_filter(
                $this->rows("SELECT id, article_id, hosted_site_article_assignment_id, status, workflow_fence FROM {$p}hosted_site_allocation_requests WHERE status IN ('pending', 'allocating') OR (status = 'cancelled' AND last_error_code = 'distribution_workflow_superseded' AND hosted_site_article_assignment_id IS NULL) ORDER BY id{$lock}"),
                function (array $row) use (&$articles): bool {
                    return $row['status'] !== 'cancelled' || $this->startedByTask($this->decode($row['workflow_fence']), (int) $row['article_id'], $articles);
                },
            )),
            // These only spend AI budget. Their queue entries stay quarantined, so Core's own
            // recovery must see an interrupted run, or a person must be able to retry it.
            'continue_knowledge_drafts' => $this->rows("SELECT id, status FROM {$p}enterprise_knowledge_projects WHERE status = 'queued' ORDER BY id{$lock}"),
            'continue_url_imports' => $this->rows("SELECT id, status FROM {$p}url_import_jobs WHERE status = 'queued' ORDER BY id{$lock}"),
            'fail_topic_runs' => $this->rows("SELECT id, status FROM {$p}topic_build_runs WHERE status IN ('pending', 'running') ORDER BY id{$lock}"),
            'fail_theme_replications' => $this->rows("SELECT id, status FROM {$p}site_theme_replications WHERE status IN ('".implode("', '", self::THEME_OPEN)."') ORDER BY id{$lock}"),
            'fail_visibility_runs' => $this->rows("SELECT id, status FROM {$p}ai_visibility_runs WHERE status IN ('queued', 'running') ORDER BY id{$lock}"),
        ];
    }

    /** Starting a task sends its cancelled deliveries that were never attempted. */
    private function revivable(array $row, array &$articles): bool
    {
        $meta = $this->decode($row['remote_meta']);
        $fence = $meta['workflow_fence'] ?? null;

        return is_array($fence)
            && (((int) $row['attempt_count'] === 0 && $row['last_attempt_at'] === null) || ($meta['transport_not_started'] ?? false) === true || isset($meta['safe_retry_at']))
            && $this->startedByTask($fence, (int) $row['article_id'], $articles);
    }

    /** Core renews an automatic intent when its task starts, unless the article changed since. */
    private function startedByTask(array $fence, int $id, array &$articles): bool
    {
        $article = $articles[$id] ??= $this->article($id);

        return ($fence['origin'] ?? '') === 'automatic' && $article !== [] && (int) $article['task_id'] > 0
            && $article['publication_intent'] === 'none' && (int) ($fence['workflow_version'] ?? 0) === (int) $article['workflow_version'];
    }

    private function hold(array $found): void
    {
        $p = $this->prefix;
        $now = date('Y-m-d H:i:s');
        $each = function (string $name, string $sql, array $values) use ($found): void {
            $statement = $this->pdo->prepare($sql);
            foreach ($found[$name] as $row) {
                $statement->execute([...$values, (int) $row['id']]);
            }
        };
        // The same fields as Core's own pause, so an administrator starts the task as usual.
        $each('pause_tasks', "UPDATE {$p}tasks SET status = 'paused', schedule_enabled = 0, next_run_at = NULL, automation_version = automation_version + 1, topic_config_version = topic_config_version + CASE WHEN content_type = 'topic' THEN 1 ELSE 0 END, updated_at = ? WHERE id = ?", [$now]);
        $each('cancel_task_runs', "UPDATE {$p}task_runs SET status = 'cancelled', execution_lease_token = NULL, finished_at = ?, error_message = ? WHERE id = ?", [$now, '站点已从备份恢复，本次运行已取消。']);
        // A new workflow version also retires every quality result that could still publish.
        $each('hold_articles', "UPDATE {$p}articles SET publication_intent = CASE WHEN status = 'published' THEN 'none' ELSE 'hold' END, workflow_version = workflow_version + 1, updated_at = ? WHERE id = ?", [$now]);
        $statement = $this->pdo->prepare("UPDATE {$p}article_distributions SET status = 'failed', next_retry_at = NULL, last_error_message = ?, remote_meta = ?, updated_at = ? WHERE id = ?");
        foreach ($found['fail_deliveries'] as $row) {
            $meta = $this->decode($row['remote_meta']);
            if (is_array($meta['workflow_fence'] ?? null) && ($article = $this->article((int) $row['article_id'])) !== []) {
                // Core drops a retry bound to an older task state. Bind it to the held
                // state as a manual action, which is what a later retry will be.
                $meta['workflow_fence'] = ['origin' => 'manual', 'workflow_version' => (int) $article['workflow_version'], 'task_id' => (int) $article['task_id'],
                    'automation_version' => (int) $article['automation_version']] + $meta['workflow_fence'];
            }
            $statement->execute([self::NOTE, $row['remote_meta'] === null ? null : $this->encode($meta), $now, (int) $row['id']]);
        }
        $statement = $this->pdo->prepare("UPDATE {$p}distribution_logs SET level = 'warning', context = ? WHERE id = ?");
        foreach ($found['close_handoffs'] as $row) {
            $context = $this->decode($row['context']);
            $statement->execute([$this->encode(['status' => 'completed', 'next_at' => null, 'closed_after_restore' => $context['status'] ?? 'unknown'] + $context), (int) $row['id']]);
        }
        // The same states as Core's own failed publication, minus the automatic retry. A person
        // can retry the delivery or publish the article again.
        $each('release_site_reservations', "UPDATE {$p}hosted_site_article_assignments SET status = 'failed', reservation_expires_at = NULL, last_error_message = ?, updated_at = ? WHERE id = ?", [self::NOTE, $now]);
        $each('hold_site_requests', "UPDATE {$p}hosted_site_allocation_requests SET status = CASE WHEN hosted_site_article_assignment_id IS NULL THEN 'cancelled' ELSE 'assigned' END, next_attempt_at = NULL, last_error_code = 'restored_from_backup', last_error_message = ?, updated_at = ? WHERE id = ?", [self::NOTE, $now]);
        $each('continue_knowledge_drafts', "UPDATE {$p}enterprise_knowledge_projects SET status = 'processing', execution_lease_token = NULL, lease_expires_at = NULL, retryable_failure = TRUE, updated_at = ? WHERE id = ?", [$now]);
        $each('continue_url_imports', "UPDATE {$p}url_import_jobs SET status = 'running', execution_lease_token = NULL, lease_expires_at = NULL, retryable_failure = TRUE, updated_at = ? WHERE id = ?", [$now]);
        $each('fail_topic_runs', "UPDATE {$p}topic_build_runs SET status = 'failed', lease_token = NULL, lease_expires_at = NULL, finished_at = ?, error = ?, updated_at = ? WHERE id = ?", [$now, '站点已从备份恢复，本次生成已中断，可以重试。', $now]);
        $each('fail_theme_replications', "UPDATE {$p}site_theme_replications SET status = 'failed', error_message = ?, updated_at = ? WHERE id = ?", ['站点已从备份恢复，本次执行已中断，可以重试。', $now]);
        $each('fail_visibility_runs', "UPDATE {$p}ai_visibility_runs SET status = 'failed', error_message = ?, completed_at = ?, updated_at = ? WHERE id = ?", ['站点已从备份恢复，本次执行已中断。', $now, $now]);
    }

    private function article(int $id): array
    {
        $p = $this->prefix;

        return $this->rows("SELECT a.id, a.task_id, a.publication_intent, a.workflow_version, COALESCE(t.automation_version, 0) AS automation_version FROM {$p}articles a LEFT JOIN {$p}tasks t ON t.id = a.task_id AND t.deleted_at IS NULL WHERE a.id = ?", [$id])[0] ?? [];
    }

    private function report(string $epoch, array $found, string $result): array
    {
        $actions = [];
        $total = 0;
        foreach ($found as $name => $rows) {
            $actions[] = ['name' => $name, 'ids' => array_map(fn (array $row): int => (int) $row['id'], $rows)];
            $total += count($rows);
        }
        $orders = $this->rows("SELECT id FROM {$this->prefix}manual_publications WHERE status IN ('ready', 'in_progress') ORDER BY id");

        return [
            'schema_version' => 1, 'status' => 'pass', 'result' => $result, 'epoch' => $epoch, 'total' => $total, 'actions' => $actions,
            'checks' => [['name' => 'manual_publications', 'ids' => array_map(fn (array $row): int => (int) $row['id'], $orders)]],
            'rows_sha256' => hash('sha256', $this->encode($found)),
        ];
    }

    private function rows(string $sql, array $values = []): array
    {
        $statement = $this->pdo->prepare($sql);
        $statement->execute($values);

        return $statement->fetchAll(PDO::FETCH_ASSOC);
    }

    private function decode(mixed $value): array
    {
        $decoded = is_string($value) ? json_decode($value, true, 512, JSON_THROW_ON_ERROR) : null;

        return is_array($decoded) ? $decoded : [];
    }

    private function encode(array $value): string
    {
        return json_encode($value, JSON_THROW_ON_ERROR);
    }
}

if (PHP_SAPI === 'cli' && realpath($_SERVER['SCRIPT_FILENAME'] ?? '') === __FILE__) {
    try {
        [, $mode, $epoch, $transaction, $expected] = $argv + ['', '', '', '', ''];
        if (!in_array($mode, ['inspect', 'apply'], true) || preg_match('/^[a-f0-9]{32}$/D', $epoch) !== 1
            || ($mode === 'apply') !== (preg_match('/^[a-f0-9]{64}$/D', $expected) === 1)) {
            throw new RuntimeException('invalid_arguments');
        }
        $boundary = static function () use ($epoch, $transaction): void {
            $state = json_decode((string) file_get_contents('/run/geoflow-recovery-control/state.json'), true, 16, JSON_THROW_ON_ERROR);
            if (($state['phase'] ?? null) !== 'http_ready' || ($state['epoch'] ?? null) !== $epoch || ($state['transaction_id'] ?? null) !== $transaction) {
                throw new RuntimeException('invalid_boundary');
            }
        };
        $boundary();
        require '/var/www/html/vendor/autoload.php';
        $app = require '/var/www/html/bootstrap/app.php';
        $app->make(Illuminate\Contracts\Console\Kernel::class)->bootstrap();
        $connection = Illuminate\Support\Facades\DB::connection();
        $reopen = new GeoFlowRecoveryReopen($connection->getPdo(), $connection->getTablePrefix());
        echo json_encode($mode === 'inspect' ? $reopen->inspect($epoch) : $reopen->apply($epoch, $expected), JSON_THROW_ON_ERROR)."\n";
    } catch (Throwable $error) {
        // Database messages can quote row contents, so only fixed codes leave the program.
        fwrite(STDERR, 'recovery_reopen_failed: '.($error instanceof RuntimeException && preg_match('/^[a-z_]+$/D', $error->getMessage()) === 1 ? $error->getMessage() : $error::class)."\n");
        exit(1);
    }
}
