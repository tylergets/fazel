#include "internal.h"
#include "public.h"

#if !defined(FLAG_left) || !defined(FLAG_base) || defined(LOCAL_left)
#error "expected only exported defines"
#endif

int answer() {
    if constexpr (CLIENT > 0) return value + CLIENT;
    return 0;
}
