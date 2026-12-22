#pragma once

namespace aico {

// Rockit exposes process-global media state. Keep all users in this process on
// one reference-counted lifetime so VENC cannot tear SYS down while audio is
// still active (or vice versa).
bool acquire_rockit_system();
void release_rockit_system();

// Frame Service opts in before starting its workers. Initialization is still
// lazy; after the first successful acquire, only process exit tears down SYS.
void retain_rockit_system_for_process();

}  // namespace aico
