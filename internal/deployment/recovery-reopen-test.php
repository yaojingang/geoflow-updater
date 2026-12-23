<?php

declare(strict_types=1);

require __DIR__.'/recovery-reopen.php';

$count = 0;
$check = static function (bool $condition, string $message) use (&$count): void {
    $count++;
    if (!$condition) {
        throw new RuntimeException($message);
    }
};
$epoch = str_repeat('a', 32);
$fence = static fn (int $workflow, string $origin = 'automatic'): array => ['workflow_version' => $workflow, 'task_id' => 1, 'automation_version' => 5, 'origin' => $origin];

$site = static function () use ($fence): PDO {
    $pdo = new PDO('sqlite::memory:');
    foreach ([
        'tasks' => 'id INTEGER PRIMARY KEY, status TEXT, schedule_enabled INTEGER, next_run_at TEXT, content_type TEXT, automation_version INTEGER, topic_config_version INTEGER, deleted_at TEXT, updated_at TEXT',
        'task_runs' => 'id INTEGER PRIMARY KEY, status TEXT, finished_at TEXT, error_message TEXT, execution_lease_token TEXT',
        'articles' => 'id INTEGER PRIMARY KEY, task_id INTEGER, status TEXT, publication_intent TEXT, workflow_version INTEGER, updated_at TEXT',
        'article_distributions' => 'id INTEGER PRIMARY KEY, article_id INTEGER, distribution_channel_id INTEGER, status TEXT, attempt_count INTEGER, last_attempt_at TEXT, next_retry_at TEXT, last_error_message TEXT, remote_meta TEXT, updated_at TEXT',
        'distribution_logs' => 'id INTEGER PRIMARY KEY, event TEXT, level TEXT, context TEXT',
        'hosted_site_profiles' => 'id INTEGER PRIMARY KEY, distribution_channel_id INTEGER',
        'hosted_site_article_assignments' => 'id INTEGER PRIMARY KEY, article_id INTEGER, hosted_site_profile_id INTEGER, status TEXT, reservation_expires_at TEXT, last_error_message TEXT, updated_at TEXT',
        'hosted_site_allocation_requests' => 'id INTEGER PRIMARY KEY, article_id INTEGER, hosted_site_article_assignment_id INTEGER, status TEXT, next_attempt_at TEXT, last_error_code TEXT, last_error_message TEXT, workflow_fence TEXT, updated_at TEXT',
        'manual_publications' => 'id INTEGER PRIMARY KEY, status TEXT',
        'enterprise_knowledge_projects' => 'id INTEGER PRIMARY KEY, status TEXT, execution_lease_token TEXT, lease_expires_at TEXT, retryable_failure INTEGER, updated_at TEXT',
        'url_import_jobs' => 'id INTEGER PRIMARY KEY, status TEXT, execution_lease_token TEXT, lease_expires_at TEXT, retryable_failure INTEGER, updated_at TEXT',
        'topic_build_runs' => 'id INTEGER PRIMARY KEY, status TEXT, lease_token TEXT, lease_expires_at TEXT, finished_at TEXT, error TEXT, updated_at TEXT',
        'site_theme_replications' => 'id INTEGER PRIMARY KEY, status TEXT, error_message TEXT, updated_at TEXT',
        'ai_visibility_runs' => 'id INTEGER PRIMARY KEY, status TEXT, error_message TEXT, completed_at TEXT, updated_at TEXT',
    ] as $table => $columns) {
        $pdo->exec("CREATE TABLE {$table} ({$columns})");
    }
    $insert = static function (string $table, array $row) use ($pdo): void {
        $pdo->prepare('INSERT INTO '.$table.' ('.implode(', ', array_keys($row)).') VALUES ('.implode(', ', array_fill(0, count($row), '?')).')')->execute(array_values($row));
    };
    $insert('tasks', ['id' => 1, 'status' => 'active', 'schedule_enabled' => 1, 'next_run_at' => 'soon', 'content_type' => 'article', 'automation_version' => 5, 'topic_config_version' => 2]);
    $insert('tasks', ['id' => 2, 'status' => 'active', 'schedule_enabled' => 1, 'next_run_at' => 'soon', 'content_type' => 'topic', 'automation_version' => 1, 'topic_config_version' => 2]);
    $insert('tasks', ['id' => 3, 'status' => 'paused', 'schedule_enabled' => 0, 'content_type' => 'article', 'automation_version' => 8, 'topic_config_version' => 1]);
    foreach (['pending', 'running', 'completed'] as $index => $status) {
        $insert('task_runs', ['id' => $index + 1, 'status' => $status, 'execution_lease_token' => 'lease']);
    }
    foreach ([['draft', 'scheduled'], ['draft', 'immediate'], ['published', 'none'], ['draft', 'hold'], ['published', 'immediate']] as $index => [$status, $intent]) {
        $insert('articles', ['id' => $index + 1, 'task_id' => 1, 'status' => $status, 'publication_intent' => $intent, 'workflow_version' => 3]);
    }
    $rows = [
        // id, article, status, attempts, meta
        [1, 1, 'queued', 0, ['workflow_fence' => $fence(3), 'keep' => 'value']],
        [2, 3, 'sending', 1, ['workflow_fence' => $fence(3)]],
        [3, 3, 'queued', 0, null],
        [4, 3, 'cancelled', 0, ['workflow_fence' => $fence(3)]],
        [5, 3, 'cancelled', 1, ['workflow_fence' => $fence(3)]],
        [6, 3, 'cancelled', 1, ['workflow_fence' => $fence(3), 'transport_not_started' => true]],
        [7, 3, 'cancelled', 0, ['workflow_fence' => $fence(2)]],
        [8, 3, 'cancelled', 0, ['workflow_fence' => $fence(3, 'manual')]],
        [9, 3, 'synced', 1, ['workflow_fence' => $fence(3)]],
        [10, 3, 'failed', 3, ['workflow_fence' => $fence(3)]],
        [11, 3, 'awaiting_extension', 0, ['workflow_fence' => $fence(3)]],
    ];
    foreach ($rows as [$id, $article, $status, $attempts, $meta]) {
        $insert('article_distributions', ['id' => $id, 'article_id' => $article, 'status' => $status, 'attempt_count' => $attempts,
            'last_attempt_at' => $attempts > 0 ? 'then' : null, 'next_retry_at' => 'soon', 'remote_meta' => $meta === null ? null : json_encode($meta)]);
    }
    $insert('hosted_site_profiles', ['id' => 1, 'distribution_channel_id' => 50]);
    // A failed earlier delivery, then the one that went out.
    foreach ([[20, 20, 'failed'], [21, 21, 'failed'], [22, 21, 'synced'], [23, 22, 'synced']] as [$id, $article, $status]) {
        $insert('article_distributions', ['id' => $id, 'article_id' => $article, 'distribution_channel_id' => 50, 'status' => $status, 'attempt_count' => 1]);
    }
    foreach ([[1, 20, 'reserved'], [2, 21, 'reserved'], [3, 22, 'published'], [4, 23, 'reserved'], [5, 24, 'failed']] as [$id, $article, $status]) {
        $insert('hosted_site_article_assignments', ['id' => $id, 'article_id' => $article, 'hosted_site_profile_id' => 1, 'status' => $status, 'reservation_expires_at' => $status === 'reserved' ? 'soon' : null]);
    }
    foreach ([
        // id, article, assignment, status, code, fence
        [1, 20, 1, 'assigned', null, $fence(3)],
        [2, 24, 5, 'pending', 'publish_failed', $fence(3)],
        [3, 3, null, 'pending', 'no_capacity', $fence(3)],
        [4, 3, null, 'allocating', null, $fence(3, 'manual')],
        [5, 3, null, 'cancelled', 'distribution_workflow_superseded', $fence(3)],
        [6, 3, null, 'cancelled', 'distribution_workflow_superseded', $fence(2)],
        [7, 3, null, 'cancelled', 'distribution_workflow_superseded', $fence(3, 'manual')],
        [8, 3, null, 'cancelled', 'duplicate_content', $fence(3)],
    ] as [$id, $article, $assignment, $status, $code, $bound]) {
        $insert('hosted_site_allocation_requests', ['id' => $id, 'article_id' => $article, 'hosted_site_article_assignment_id' => $assignment, 'status' => $status, 'next_attempt_at' => 'soon', 'last_error_code' => $code, 'workflow_fence' => json_encode($bound)]);
    }
    foreach (['waiting', 'completed', 'cancelled'] as $index => $status) {
        $insert('distribution_logs', ['id' => $index + 1, 'event' => 'publication.delivery_handoff', 'level' => 'info', 'context' => json_encode(['status' => $status, 'fence' => $fence(3), 'next_at' => 'soon'])]);
    }
    $insert('distribution_logs', ['id' => 4, 'event' => 'distribution.synced', 'level' => 'info', 'context' => json_encode(['status' => 'waiting'])]);
    foreach (['ready', 'in_progress', 'completed'] as $index => $status) {
        $insert('manual_publications', ['id' => $index + 1, 'status' => $status]);
    }
    foreach (['enterprise_knowledge_projects', 'url_import_jobs'] as $table) {
        $insert($table, ['id' => 1, 'status' => 'queued', 'execution_lease_token' => 'lease', 'retryable_failure' => 0]);
        $insert($table, ['id' => 2, 'status' => 'completed', 'retryable_failure' => 0]);
    }
    $insert('topic_build_runs', ['id' => 1, 'status' => 'pending']);
    $insert('topic_build_runs', ['id' => 2, 'status' => 'running', 'lease_token' => 'lease']);
    $insert('topic_build_runs', ['id' => 3, 'status' => 'succeeded']);
    $insert('site_theme_replications', ['id' => 1, 'status' => 'analyzing']);
    $insert('site_theme_replications', ['id' => 2, 'status' => 'ready']);
    $insert('ai_visibility_runs', ['id' => 1, 'status' => 'running']);
    $insert('ai_visibility_runs', ['id' => 2, 'status' => 'completed']);

    return $pdo;
};
$all = static function (PDO $pdo): string {
    $rows = [];
    foreach ($pdo->query("SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name")->fetchAll(PDO::FETCH_COLUMN) as $table) {
        $rows[$table] = $pdo->query("SELECT * FROM {$table} ORDER BY id")->fetchAll(PDO::FETCH_ASSOC);
    }

    return json_encode($rows, JSON_THROW_ON_ERROR);
};

try {
    $pdo = $site();
    $before = $all($pdo);
    $reopen = new GeoFlowRecoveryReopen($pdo);
    $plan = $reopen->inspect($epoch);
    $check($before === $all($pdo), 'the preview changed data');
    $check($plan['rows_sha256'] === $reopen->inspect($epoch)['rows_sha256'], 'the preview is not stable');
    $actions = array_column($plan['actions'], 'ids', 'name');
    $expected = [
        'pause_tasks' => [1, 2], 'cancel_task_runs' => [1, 2], 'hold_articles' => [1, 2, 5], 'fail_deliveries' => [1, 2, 3, 4, 6], 'close_handoffs' => [1, 3],
        'release_site_reservations' => [1, 4], 'hold_site_requests' => [2, 3, 4, 5],
        'continue_knowledge_drafts' => [1], 'continue_url_imports' => [1], 'fail_topic_runs' => [1, 2], 'fail_theme_replications' => [1], 'fail_visibility_runs' => [1],
    ];
    $check($actions === $expected, 'unexpected plan: '.json_encode($actions));
    $check($plan['checks'] === [['name' => 'manual_publications', 'ids' => [1, 2]]], 'open manual publications are not listed');

    try {
        $reopen->apply($epoch, str_repeat('0', 64));
        $check(false, 'an unreviewed plan was applied');
    } catch (RuntimeException $error) {
        $check($error->getMessage() === 'plan_changed' && $before === $all($pdo), 'a refused plan changed data');
    }

    $check($reopen->apply($epoch, $plan['rows_sha256'])['total'] === $plan['total'], 'applied rows differ from the preview');
    $after = $all($pdo);
    $check($reopen->apply($epoch, $plan['rows_sha256'])['total'] === 0 && $after === $all($pdo), 'a repeated call changed data again');
    $check($reopen->inspect($epoch)['total'] === 0, 'pending work remains');

    $row = static fn (string $table, int $id): array => $pdo->query("SELECT * FROM {$table} WHERE id = {$id}")->fetch(PDO::FETCH_ASSOC);
    $task = $row('tasks', 1);
    $check($task['status'] === 'paused' && (int) $task['schedule_enabled'] === 0 && $task['next_run_at'] === null && (int) $task['automation_version'] === 6 && (int) $task['topic_config_version'] === 2, 'task was not paused like Core does');
    $check((int) $row('tasks', 2)['topic_config_version'] === 3 && (int) $row('tasks', 3)['automation_version'] === 8, 'wrong task versions');
    $check($row('task_runs', 2)['status'] === 'cancelled' && $row('task_runs', 2)['execution_lease_token'] === null && $row('task_runs', 3)['status'] === 'completed', 'wrong task runs');
    $check($row('articles', 1)['publication_intent'] === 'hold' && (int) $row('articles', 1)['workflow_version'] === 4 && $row('articles', 1)['status'] === 'draft', 'automatic draft was not held');
    $check($row('articles', 5)['publication_intent'] === 'none' && $row('articles', 5)['status'] === 'published' && (int) $row('articles', 3)['workflow_version'] === 3, 'published article changed state');
    $delivery = $row('article_distributions', 1);
    $meta = json_decode($delivery['remote_meta'], true);
    $check($delivery['status'] === 'failed' && $delivery['next_retry_at'] === null && $delivery['last_error_message'] !== '' && $meta['keep'] === 'value', 'delivery can still leave by itself');
    $check($meta['workflow_fence'] === ['origin' => 'manual', 'workflow_version' => 4, 'task_id' => 1, 'automation_version' => 6], 'a manual retry would be rejected');
    $check($row('article_distributions', 3)['remote_meta'] === null, 'a delivery without a fence gained one');
    foreach ([5, 7, 8] as $id) {
        $check($row('article_distributions', $id)['status'] === 'cancelled', "delivery {$id} cannot return by itself and must stay cancelled");
    }
    $check($row('article_distributions', 9)['status'] === 'synced' && $row('article_distributions', 11)['status'] === 'awaiting_extension', 'finished or manual deliveries changed');
    $handoff = json_decode($row('distribution_logs', 1)['context'], true);
    $check($handoff['status'] === 'completed' && $handoff['closed_after_restore'] === 'waiting' && $handoff['next_at'] === null && $handoff['fence'] === $fence(3), 'handoff is still open');
    $check(json_decode($row('distribution_logs', 4)['context'], true)['status'] === 'waiting', 'an unrelated log changed');
    foreach ([1, 4] as $id) {
        $reservation = $row('hosted_site_article_assignments', $id);
        $check($reservation['status'] === 'failed' && $reservation['reservation_expires_at'] === null, "reservation {$id} would be published again");
    }
    $check($row('hosted_site_article_assignments', 2)['status'] === 'reserved' && $row('hosted_site_article_assignments', 3)['status'] === 'published', 'a delivered article lost its place on the hosted site');
    $check($row('hosted_site_allocation_requests', 2)['status'] === 'assigned' && $row('hosted_site_allocation_requests', 1)['last_error_code'] === null, 'an assigned request changed hands');
    foreach ([3, 4, 5] as $id) {
        $request = $row('hosted_site_allocation_requests', $id);
        $check($request['status'] === 'cancelled' && $request['next_attempt_at'] === null && $request['last_error_code'] === 'restored_from_backup', "hosted request {$id} would be allocated by itself");
    }
    $check($row('hosted_site_allocation_requests', 8)['last_error_code'] === 'duplicate_content', 'a closed request changed');
    $check($row('enterprise_knowledge_projects', 1)['status'] === 'processing' && $row('url_import_jobs', 1)['status'] === 'running' && $row('url_import_jobs', 1)['execution_lease_token'] === null, 'queued AI work cannot continue');
    $check($row('topic_build_runs', 2)['status'] === 'failed' && $row('topic_build_runs', 2)['lease_token'] === null && $row('site_theme_replications', 1)['status'] === 'failed' && $row('ai_visibility_runs', 1)['status'] === 'failed', 'interrupted AI work cannot be retried');
    $counts = static fn (string $json): array => array_map('count', json_decode($json, true));
    $check($counts($before) === $counts($after), 'records were deleted');

    $pdo = $site();
    $before = $all($pdo);
    $reopen = new GeoFlowRecoveryReopen($pdo);
    $plan = $reopen->inspect($epoch);
    $pdo->exec("CREATE TRIGGER stop BEFORE UPDATE ON ai_visibility_runs BEGIN SELECT RAISE(ABORT, 'interrupted'); END");
    try {
        $reopen->apply($epoch, $plan['rows_sha256']);
        $check(false, 'missing simulated interruption');
    } catch (PDOException) {
        $check($before === $all($pdo), 'an interrupted call kept part of its changes');
    }

    $pdo->exec('ALTER TABLE articles DROP COLUMN publication_intent');
    try {
        $reopen->inspect($epoch);
        $check(false, 'an unknown schema was accepted');
    } catch (PDOException) {
        $check(true, 'unknown schema refused');
    }
    echo json_encode(['status' => 'pass', 'assertions' => $count])."\n";
} catch (Throwable $error) {
    fwrite(STDERR, $error->getMessage().' at line '.$error->getLine()."\n");
    exit(1);
}
