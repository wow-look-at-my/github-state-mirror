SELECT number, touched_at FROM pull_requests
		 WHERE owner = ? AND repo = ? AND state = 'OPEN' AND head_ref_name = ?
		   AND lower(head_repo_full_name) = lower(?)
		 ORDER BY touched_at DESC LIMIT 1