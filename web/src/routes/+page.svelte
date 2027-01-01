<script lang="ts">
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { auth } from '#lib/stores/auth.svelte.js';

	onMount(async () => {
		const answered = await auth.loadUser();
		// Without an answer the session is still there: the dashboard waits for it.
		if (auth.isAuthenticated || !answered) {
			goto('/dashboard', { replace: true });
		} else {
			goto('/login', { replace: true });
		}
	});
</script>
