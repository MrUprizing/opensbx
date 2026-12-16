# Summarize Go -covermode=set profiles from the same revision. With -coverpkg,
# binaries and platforms share blocks. Count a block once if any binary hit it.
{ sub(/\r$/, "") }

FNR == 1 {
    if (profiles && !profileStatements) invalid = 1
    profiles++
    profileStatements = 0
    if (NF != 2 || $1 != "mode:" || $2 != "set") invalid = 1
    next
}

NF != 3 || $1 !~ /[.]go:[0-9]+[.][0-9]+,[0-9]+[.][0-9]+$/ || $2 !~ /^[0-9]+$/ || $3 !~ /^[01]$/ {
    invalid = 1
    next
}

{
    profileStatements += $2
    block = $1
    pkg = block
    sub("/[^/]+$", "", pkg)
    if (!(block in size)) {
        size[block] = $2
        total[pkg] += $2
        statements += $2
    } else if (size[block] != $2) {
        invalid = 1
    }
    if ($3 && !(block in hit)) {
        hit[block] = 1
        covered[pkg] += $2
        executed += $2
    }
}

END {
    if (minimum != "" && (minimum !~ /^[0-9]+([.][0-9]+)?$/ || minimum > 100)) {
        print "Invalid coverage threshold" > "/dev/stderr"
        exit 2
    }
    # Empty files never trigger FNR == 1. Count all explicit profile arguments.
    if (invalid || !profileStatements || profiles != ARGC - 1) {
        print "Invalid or empty Go coverage profile" > "/dev/stderr"
        exit 2
    }
    printf "%-45s %10s %10s %10s\n", "Package", "Covered", "Statements", "Coverage"
    for (pkg in total) {
        if (total[pkg])
            printf "%-45s %10d %10d %9.2f%%\n", pkg, covered[pkg], total[pkg], 100 * covered[pkg] / total[pkg]
    }
    printf "%-45s %10d %10d %9.2f%%\n", "Total", executed, statements, 100 * executed / statements
    if (100 * executed < minimum * statements) {
        printf "Coverage (%d/%d) is below the required %g%%\n", executed, statements, minimum > "/dev/stderr"
        exit 1
    }
}
